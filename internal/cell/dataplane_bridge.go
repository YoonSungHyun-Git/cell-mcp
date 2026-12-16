package cell

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"
	"weak"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/dataplane"
)

type dataOwnerKey struct{}

// sessionOwners assigns a stable, unguessable owner key to each upstream client session.
// Streamable HTTP sessions have an ID; stdio and legacy SSE sessions do not, so those are
// keyed by a weak pointer to the session object (which does not keep it alive).
//
// At most maxTrackedSessionOwners connections are tracked. When the table is full, entries
// for collected sessions are dropped first; if it is still full, the oldest live connections
// are forgotten. A forgotten connection gets a new owner key on its next call, so its earlier
// handles become unreachable and expire with the Data Plane TTL.
type sessionOwners struct {
	mu    sync.Mutex
	m     map[weak.Pointer[mcp.ServerSession]]string
	order []weak.Pointer[mcp.ServerSession] // insertion order, oldest first
}

const maxTrackedSessionOwners = 1024

func (s *sessionOwners) ownerFor(ss *mcp.ServerSession) string {
	if id := ss.ID(); id != "" {
		return "session:" + id
	}
	return s.ownerForWeak(weak.Make(ss))
}

func (s *sessionOwners) ownerForWeak(wp weak.Pointer[mcp.ServerSession]) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = make(map[weak.Pointer[mcp.ServerSession]]string)
	}
	if owner, ok := s.m[wp]; ok {
		return owner
	}
	if len(s.m) >= maxTrackedSessionOwners {
		s.pruneLocked()
	}
	var b [16]byte
	_, _ = rand.Read(b[:])
	owner := "conn:" + hex.EncodeToString(b[:])
	s.m[wp] = owner
	s.order = append(s.order, wp)
	return owner
}

// pruneLocked makes room for one more entry, keeping len(s.m) below maxTrackedSessionOwners.
func (s *sessionOwners) pruneLocked() {
	kept := s.order[:0]
	for _, k := range s.order {
		if k.Value() == nil {
			delete(s.m, k)
			continue
		}
		kept = append(kept, k)
	}
	clear(s.order[len(kept):])
	s.order = kept
	if excess := len(s.order) - maxTrackedSessionOwners + 1; excess > 0 {
		for _, k := range s.order[:excess] {
			delete(s.m, k)
		}
		n := copy(s.order, s.order[excess:])
		clear(s.order[n:])
		s.order = s.order[:n]
	}
}

func (s *sessionOwners) tracked() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.m)
}

// withDataOwner binds the Zero-Copy handle owner (the upstream client session) to ctx,
// unless an outer handler already did (e.g. execute_tool or cell__ref_pipe forwarding).
// Calls without a session (the authenticated REST control API) use the empty owner.
func (c *Cell) withDataOwner(ctx context.Context, req *mcp.CallToolRequest) context.Context {
	if _, ok := ctx.Value(dataOwnerKey{}).(string); ok {
		return ctx
	}
	owner := ""
	if req != nil && req.Session != nil {
		owner = c.sessionOwners.ownerFor(req.Session)
	}
	return context.WithValue(ctx, dataOwnerKey{}, owner)
}

// store returns the Data Plane view for the client session bound to ctx, so handles
// created by one upstream session cannot be listed or resolved by another.
func (c *Cell) store(ctx context.Context) *dataplane.Store {
	owner, _ := ctx.Value(dataOwnerKey{}).(string)
	return c.dataPlane.Scoped(owner)
}

// resolveToolArgs dereferences any `cell-ref://<id>[#selector]` handles or `{{cell-ref://...}}`
// templates inside rawArgs directly from the Zero-Copy Data Plane.
func (c *Cell) resolveToolArgs(ctx context.Context, rawArgs json.RawMessage, inputSchema any) (json.RawMessage, error) {
	if c.dataPlane == nil {
		return rawArgs, nil
	}
	resolved, _, err := dataplane.ResolveArguments(c.store(ctx), rawArgs, inputSchema)
	if err != nil {
		return nil, err
	}
	return resolved, nil
}

// maybeSpillToolResult intercepts bulky downstream tool outputs (>= ThresholdBytes), stores
// the lossless raw bytes in the Zero-Copy Data Plane, and returns a compact Handle Card to the LLM.
//
// Results of tools that declare an outputSchema pass through unchanged unless
// dataplane.spill_structured is set: a spilled result has no structuredContent, which clients
// that validate structured output reject. Images pass through as ImageContent unless
// dataplane.spill_images is set.
func (c *Cell) maybeSpillToolResult(ctx context.Context, qualifiedToolName string, res *mcp.CallToolResult) *mcp.CallToolResult {
	if c.dataPlane == nil || !c.dataPlane.Enabled() || res == nil || res.IsError {
		return res
	}
	dpCfg := c.cfg.DataPlane
	if !dpCfg.SpillStructured {
		if entry, ok := c.reg.LookupTool(qualifiedToolName); ok && entry.Tool != nil && entry.Tool.OutputSchema != nil {
			return res
		}
	}
	store := c.store(ctx)
	threshold := c.dataPlane.ThresholdBytes()
	imageThreshold := threshold
	if dpCfg.ImageThresholdBytes > 0 {
		imageThreshold = dpCfg.ImageThresholdBytes
	}

	spilled := false
	var spilledTexts []string
	newContents := make([]mcp.Content, 0, len(res.Content)+1)
	for _, content := range res.Content {
		switch cItem := content.(type) {
		case *mcp.TextContent:
			if len(cItem.Text) < threshold {
				newContents = append(newContents, content)
				continue
			}
			raw := []byte(cItem.Text)
			blob, prof, err := store.PutWithProfile(qualifiedToolName, raw, "")
			if err != nil {
				return spillRefusedResult(qualifiedToolName, err)
			}
			card := dataplane.BuildHandleCard(blob, prof)
			c.dataPlane.RecordSpillSavings(len(raw), len(card))

			newContents = append(newContents, &mcp.TextContent{Text: card})
			spilledTexts = append(spilledTexts, cItem.Text)
			spilled = true

		case *mcp.ImageContent:
			if !dpCfg.SpillImages || len(cItem.Data) < imageThreshold {
				newContents = append(newContents, content)
				continue
			}
			blob, prof, err := store.PutBinary(qualifiedToolName, cItem.Data, cItem.MIMEType)
			if err != nil {
				return spillRefusedResult(qualifiedToolName, err)
			}
			card := dataplane.BuildHandleCard(blob, prof)
			// Base64 overhead on wire is ~4/3 of raw binary length.
			c.dataPlane.RecordSpillSavings((len(cItem.Data)*4)/3, len(card))

			newContents = append(newContents, &mcp.TextContent{Text: card})
			spilled = true

		default:
			newContents = append(newContents, content)
		}
	}

	// StructuredContent counts toward the threshold on its own: a large structured payload
	// spills even when the text content is small. It is stored as a separate blob unless a
	// spilled text item already holds the same JSON (the usual text serialization).
	structured := res.StructuredContent
	if structured != nil {
		raw, err := json.Marshal(structured)
		if err == nil && len(raw) >= threshold {
			if !anySameJSON(spilledTexts, raw) {
				blob, prof, err := store.PutWithProfile(qualifiedToolName, raw, "application/json")
				if err != nil {
					return spillRefusedResult(qualifiedToolName, err)
				}
				card := dataplane.BuildHandleCard(blob, prof)
				c.dataPlane.RecordSpillSavings(len(raw), len(card))
				newContents = append(newContents, &mcp.TextContent{Text: card})
			}
			structured = nil
			spilled = true
		}
	}

	if !spilled {
		return res
	}

	return &mcp.CallToolResult{
		Meta:    res.Meta,
		Content: newContents,
		// Small StructuredContent is kept; bulky StructuredContent was replaced by a Handle Card.
		StructuredContent: structured,
		IsError:           res.IsError,
	}
}

// anySameJSON reports whether one of texts encodes the same JSON value as canonical, which
// json.Marshal produced (sorted keys, no extra whitespace).
func anySameJSON(texts []string, canonical []byte) bool {
	for _, t := range texts {
		if t == string(canonical) {
			return true
		}
		var v any
		if json.Unmarshal([]byte(t), &v) != nil {
			continue
		}
		if again, err := json.Marshal(v); err == nil && string(again) == string(canonical) {
			return true
		}
	}
	return false
}

// spillRefusedResult replaces a result the data plane cannot hold. Passing it through
// unchanged would put the whole oversized payload into the client's context.
func spillRefusedResult(qualifiedToolName string, err error) *mcp.CallToolResult {
	return toolErrorResult(fmt.Errorf("the result of %s was not returned: %w. Ask the tool for less data (filter, page or select fields), or raise dataplane.max_memory_mb / dataplane.max_disk_mb",
		qualifiedToolName, err))
}

// registerDataPlaneTools exposes built-in Zero-Copy IPC operators so the LLM can inspect,
// filter/sort/project, or pipeline massive payloads between MCP servers with zero token waste.
func (c *Cell) registerDataPlaneTools() {
	// 1. cell__ref_inspect
	c.server.AddTool(
		&mcp.Tool{
			Name: "cell__ref_inspect",
			Description: "Inspect a slice, JSON path, or regex-matched subset of a Zero-Copy Data Plane handle (cell-ref://...) " +
				"without dumping the full payload into context.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"ref"},
				"properties": map[string]any{
					"ref":      map[string]any{"type": "string", "description": "Zero-copy handle URI (e.g. 'cell-ref://a1b2c3d4')."},
					"selector": map[string]any{"type": "string", "description": "Optional JSON path/slice ('$.items[0:10]') or line range ('lines:1-50')."},
					"grep":     map[string]any{"type": "string", "description": "Optional regex filter applied per array element or text line."},
					"offset":   map[string]any{"type": "integer", "description": "Pagination offset (default 0)."},
					"limit":    map[string]any{"type": "integer", "description": "Max items/lines to return (default 20, max 200)."},
				},
			},
		},
		func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			ctx = c.withDataOwner(ctx, req)
			var in dataplane.InspectRequest
			if req != nil && req.Params != nil && len(req.Params.Arguments) > 0 {
				if err := json.Unmarshal(req.Params.Arguments, &in); err != nil {
					return toolErrorResult(fmt.Errorf("invalid cell__ref_inspect arguments: %w", err)), nil
				}
			}
			res, err := dataplane.Inspect(c.store(ctx), in)
			if err != nil {
				return toolErrorResult(err), nil
			}
			raw, _ := json.MarshalIndent(res, "", "  ")
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}}}, nil
		},
	)

	// 2. cell__ref_transform
	c.server.AddTool(
		&mcp.Tool{
			Name: "cell__ref_transform",
			Description: "Deterministically filter, sort, project fields, and limit a JSON array inside a Zero-Copy handle " +
				"directly inside Cell-MCP (0 LLM tokens), returning a new cell-ref:// handle (and preview).",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"ref"},
				"properties": map[string]any{
					"ref":           map[string]any{"type": "string", "description": "Source cell-ref:// handle URI."},
					"selector":      map[string]any{"type": "string", "description": "Optional nested JSON array selector (e.g. '$.rows')."},
					"filter_field":  map[string]any{"type": "string", "description": "Object field to filter on."},
					"filter_op":     map[string]any{"type": "string", "description": "Operator: eq, ne, contains, gt, gte, lt, lte (default eq)."},
					"filter_value":  map[string]any{"description": "Value to compare against."},
					"select_fields": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Keep only these fields per row."},
					"sort_by":       map[string]any{"type": "string", "description": "Field name to sort rows by."},
					"desc":          map[string]any{"type": "boolean", "description": "Sort descending when true."},
					"limit":         map[string]any{"type": "integer", "description": "Maximum rows to keep."},
				},
			},
		},
		func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			ctx = c.withDataOwner(ctx, req)
			var in dataplane.TransformRequest
			if req != nil && req.Params != nil && len(req.Params.Arguments) > 0 {
				if err := json.Unmarshal(req.Params.Arguments, &in); err != nil {
					return toolErrorResult(fmt.Errorf("invalid cell__ref_transform arguments: %w", err)), nil
				}
			}
			trRes, err := dataplane.Transform(c.store(ctx), in)
			if err != nil {
				return toolErrorResult(err), nil
			}
			newBlob, prof, err := c.store(ctx).PutWithProfile("cell__ref_transform", trRes.Data, "application/json")
			if err != nil {
				return toolErrorResult(fmt.Errorf("storing cell__ref_transform output: %w", err)), nil
			}
			payload := map[string]any{
				"ref":          newBlob.URI,
				"input_count":  trRes.InputCount,
				"output_count": trRes.OutputCount,
				"size_bytes":   newBlob.SizeBytes,
				"sha256":       newBlob.SHA256[:12],
				"summary":      prof.Summary,
				"preview":      prof.Preview,
			}
			raw, _ := json.MarshalIndent(payload, "", "  ")
			c.dataPlane.RecordSpillSavings(len(trRes.Data), len(raw))
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}}}, nil
		},
	)

	// 3. cell__ref_pipe
	c.server.AddTool(
		&mcp.Tool{
			Name: "cell__ref_pipe",
			Description: "Execute a multi-step Zero-Copy MCP tool pipeline inside Cell-MCP without passing intermediate outputs through the LLM. " +
				"Use '$prev' (or '$prev#$.field', '$steps[0]') inside any step's arguments to wire the previous step's raw output directly into the next tool.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"steps"},
				"properties": map[string]any{
					"steps": map[string]any{
						"type":        "array",
						"description": "Ordered list of {tool, arguments} pipeline steps.",
						"items": map[string]any{
							"type":     "object",
							"required": []string{"tool"},
							"properties": map[string]any{
								"tool":      map[string]any{"type": "string", "description": "Qualified tool name ({server}__{tool})."},
								"arguments": map[string]any{"type": "object", "description": "Arguments JSON object; may reference '$prev' or '$steps[i]'."},
							},
						},
					},
				},
			},
		},
		c.handleRefPipe,
	)

	// 4. cell__ref_list
	c.server.AddTool(
		&mcp.Tool{
			Name:        "cell__ref_list",
			Description: "List this session's active Zero-Copy Data Plane handles and its usage against the shared limits.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		},
		func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			ctx = c.withDataOwner(ctx, req)
			raw, _ := json.MarshalIndent(map[string]any{
				"stats":   c.store(ctx).ViewStats(),
				"handles": c.store(ctx).List(),
			}, "", "  ")
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}}}, nil
		},
	)
}

type pipeStep struct {
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments"`
}

func (c *Cell) handleRefPipe(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	ctx = c.withDataOwner(ctx, req)
	var in struct {
		Steps []pipeStep `json:"steps"`
	}
	if req == nil || req.Params == nil || len(req.Params.Arguments) == 0 {
		return toolErrorResult(fmt.Errorf("cell__ref_pipe requires a non-empty 'steps' array")), nil
	}
	if err := json.Unmarshal(req.Params.Arguments, &in); err != nil {
		return toolErrorResult(fmt.Errorf("invalid cell__ref_pipe arguments: %w", err)), nil
	}
	if len(in.Steps) == 0 {
		return toolErrorResult(fmt.Errorf("cell__ref_pipe requires at least one step")), nil
	}
	if maxSteps := c.cfg.DataPlane.MaxPipeSteps; maxSteps > 0 && len(in.Steps) > maxSteps {
		return toolErrorResult(fmt.Errorf("cell__ref_pipe accepts at most %d steps (dataplane.max_pipe_steps), got %d",
			maxSteps, len(in.Steps))), nil
	}

	stepRefs := make([]string, 0, len(in.Steps))
	var lastRes *mcp.CallToolResult

	for idx, step := range in.Steps {
		if strings.TrimSpace(step.Tool) == "" {
			return toolErrorResult(fmt.Errorf("step[%d]: missing 'tool' name", idx)), nil
		}

		// Substitute "$prev" and "$steps[k]" placeholders with the concrete cell-ref:// URIs.
		argsRaw := substitutePipePlaceholders(step.Arguments, stepRefs)

		// Execute raw downstream call WITHOUT spilling intermediate results yet; we always store
		// intermediate raw outputs in the Data Plane so the next step can dereference them losslessly.
		rawRes, err := c.callDownstreamRaw(ctx, step.Tool, argsRaw)
		if err != nil {
			return toolErrorResult(fmt.Errorf("step[%d] (%s): %w", idx, step.Tool, err)), nil
		}
		if rawRes != nil && rawRes.IsError {
			return rawRes, nil
		}

		lastRes = rawRes
		// Capture step's primary output (text or binary image) into the Data Plane for subsequent steps.
		if idx < len(in.Steps)-1 {
			blob, err := c.storePipeStepOutput(ctx, step.Tool, rawRes)
			if err != nil {
				return toolErrorResult(fmt.Errorf("step[%d] (%s): storing output for the next step: %w", idx, step.Tool, err)), nil
			}
			stepRefs = append(stepRefs, blob.URI)
		}
	}

	// Apply normal spill-to-handle threshold only on the FINAL pipeline output.
	return c.maybeSpillToolResult(ctx, in.Steps[len(in.Steps)-1].Tool, lastRes), nil
}

func (c *Cell) callDownstreamRaw(ctx context.Context, qualifiedName string, rawArgs json.RawMessage) (*mcp.CallToolResult, error) {
	start := time.Now()

	entry, ok := c.reg.LookupTool(qualifiedName)
	if !ok {
		err := fmt.Errorf("tool %q is currently unavailable", qualifiedName)
		c.metrics.Record(unknownToolMetricKey, time.Since(start), err.Error())
		return nil, err
	}
	if err := c.policy.Check(qualifiedName, entry.Tool); err != nil {
		c.metrics.Record(qualifiedName, time.Since(start), err.Error())
		return nil, err
	}
	org := c.getOrganelle(entry.ServerName)
	if org == nil {
		err := fmt.Errorf("downstream server %q is no longer attached", entry.ServerName)
		c.metrics.Record(qualifiedName, time.Since(start), err.Error())
		return nil, err
	}
	resolvedArgs, err := c.resolveToolArgs(ctx, rawArgs, entry.Tool.InputSchema)
	if err != nil {
		c.metrics.Record(qualifiedName, time.Since(start), err.Error())
		return nil, err
	}
	res, err := org.CallTool(ctx, entry.OriginalName, resolvedArgs)
	if err != nil {
		c.metrics.Record(qualifiedName, time.Since(start), err.Error())
		return nil, err
	}
	if res != nil && res.IsError {
		errText := strings.TrimSpace(extractPrimaryText(res))
		if errText == "" {
			errText = "downstream tool returned error"
		}
		c.metrics.Record(qualifiedName, time.Since(start), errText)
	} else {
		c.metrics.Record(qualifiedName, time.Since(start), "")
	}
	return res, nil
}

func substitutePipePlaceholders(rawArgs json.RawMessage, stepRefs []string) json.RawMessage {
	if len(rawArgs) == 0 || len(stepRefs) == 0 {
		return rawArgs
	}
	var root any
	if err := json.Unmarshal(rawArgs, &root); err != nil {
		return rawArgs
	}
	replaced := walkPipePlaceholders(root, stepRefs)
	out, err := json.Marshal(replaced)
	if err != nil {
		return rawArgs
	}
	return out
}

func walkPipePlaceholders(node any, stepRefs []string) any {
	switch v := node.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, child := range v {
			out[k] = walkPipePlaceholders(child, stepRefs)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, child := range v {
			out[i] = walkPipePlaceholders(child, stepRefs)
		}
		return out
	case string:
		lastRef := stepRefs[len(stepRefs)-1]
		// 1. Exact value reference: "$prev", "$prev#$.field", "$steps[0]", "$steps[0]#..."
		if v == "$prev" {
			return lastRef
		}
		if strings.HasPrefix(v, "$prev#") {
			return lastRef + strings.TrimPrefix(v, "$prev")
		}
		for i, ref := range stepRefs {
			tok := fmt.Sprintf("$steps[%d]", i)
			if v == tok {
				return ref
			}
			if strings.HasPrefix(v, tok+"#") {
				return ref + strings.TrimPrefix(v, tok)
			}
		}
		// 2. Explicit template interpolation inside a larger string: "{{$prev}}" or "{{$steps[0]#...}}"
		if strings.Contains(v, "{{$") {
			s := strings.ReplaceAll(v, "{{$prev}}", "{{"+lastRef+"}}")
			s = strings.ReplaceAll(s, "{{$prev#", "{{"+lastRef+"#")
			for i, ref := range stepRefs {
				tok := fmt.Sprintf("$steps[%d]", i)
				s = strings.ReplaceAll(s, "{{"+tok+"}}", "{{"+ref+"}}")
				s = strings.ReplaceAll(s, "{{"+tok+"#", "{{"+ref+"#")
			}
			return s
		}
		// Leave plain text containing "$prev" untouched.
		return v
	default:
		return v
	}
}

func (c *Cell) storePipeStepOutput(ctx context.Context, tool string, res *mcp.CallToolResult) (*dataplane.Blob, error) {
	store := c.store(ctx)
	if res != nil {
		for _, content := range res.Content {
			if img, ok := content.(*mcp.ImageContent); ok && len(img.Data) > 0 {
				blob, _, err := store.PutBinary(tool, img.Data, img.MIMEType)
				return blob, err
			}
		}
	}
	rawText := extractPrimaryText(res)
	return store.Put(tool, []byte(rawText), "")
}

func extractPrimaryText(res *mcp.CallToolResult) string {
	if res == nil {
		return ""
	}
	var parts []string
	for _, content := range res.Content {
		if tc, ok := content.(*mcp.TextContent); ok {
			parts = append(parts, tc.Text)
		}
	}
	return strings.Join(parts, "\n")
}
