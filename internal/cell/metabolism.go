package cell

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/registry"
)

const (
	metaToolSearch  = "search_tools"
	metaToolExecute = "execute_tool"
	metaToolBind    = "bind_tools"
)

// WithEmbedder attaches an optional dense vector Embedder to the Cell's SemanticRouter.
func WithEmbedder(embedder registry.Embedder) Option {
	return func(c *Cell) {
		if embedder != nil {
			c.embedder = embedder
		}
	}
}

// reconcileExposedTools synchronizes the upstream *mcp.Server tool surface against the
// Cell's routing mode (direct / auto / meta / semantic), always_expose pins, and
// dynamically bound intent tools.
func (c *Cell) reconcileExposedTools() {
	c.exposureMu.Lock()
	defer c.exposureMu.Unlock()

	rawAll := c.reg.AllTools()
	all := make([]registry.ToolEntry, 0, len(rawAll))
	byName := make(map[string]registry.ToolEntry, len(rawAll))
	for _, e := range rawAll {
		if !c.policy.Allowed(e.QualifiedName, e.Tool) {
			continue
		}
		all = append(all, e)
		byName[e.QualifiedName] = e
	}

	effectiveMode := c.computeEffectiveMode(len(all))
	wantMeta := effectiveMode == config.RoutingModeMeta || effectiveMode == config.RoutingModeSemantic

	desired := make(map[string]registry.ToolEntry)
	if effectiveMode == config.RoutingModeDirect {
		for _, e := range all {
			desired[e.QualifiedName] = e
		}
	} else {
		// Always-exposed pinned tools (exact name or glob pattern like "github__*").
		for _, e := range all {
			if matchesAnyPattern(e.QualifiedName, c.cfg.Routing.AlwaysExpose) {
				desired[e.QualifiedName] = e
			}
		}
		// Dynamically intent-bound top-K tools.
		for _, qName := range c.boundTools {
			if e, ok := byName[qName]; ok {
				desired[qName] = e
			}
		}
	}

	// Remove downstream tools that should no longer be directly exposed.
	var toRemove []string
	for qName := range c.exposedTools {
		if _, keep := desired[qName]; !keep {
			toRemove = append(toRemove, qName)
			delete(c.exposedTools, qName)
		}
	}
	if len(toRemove) > 0 {
		slices.Sort(toRemove)
		c.server.RemoveTools(toRemove...)
	}

	// Add or update desired downstream tools.
	desiredNames := make([]string, 0, len(desired))
	for qName := range desired {
		desiredNames = append(desiredNames, qName)
	}
	slices.Sort(desiredNames)
	for _, qName := range desiredNames {
		entry := desired[qName]
		prev, existed := c.exposedTools[qName]
		if existed && prev == entry.Tool {
			continue
		}
		e := entry
		c.server.AddTool(e.Tool, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return c.routeToolCall(ctx, e.QualifiedName, req)
		})
		c.exposedTools[qName] = e.Tool
	}

	// Always keep search_tools & execute_tool registered so MCP clients that cache tools/list
	// (such as Antigravity / Claude Desktop) can discover and call newly hot-absorbed servers
	// immediately without reconnecting. Toggle bind_tools when entering/leaving compressed modes.
	if !c.alwaysMetaRegistered {
		c.registerCoreMetaToolsLocked()
		c.alwaysMetaRegistered = true
	}
	if wantMeta && !c.metaToolsActive {
		c.registerBindToolLocked()
		c.metaToolsActive = true
	} else if !wantMeta && c.metaToolsActive {
		c.server.RemoveTools(metaToolBind)
		c.metaToolsActive = false
	}

	prevMode := c.effectiveRoutingMode
	c.effectiveRoutingMode = effectiveMode
	if prevMode != "" && prevMode != effectiveMode {
		c.logger.Info("adaptive routing mode transition",
			"from", prevMode,
			"to", effectiveMode,
			"catalog_tools", len(all),
			"exposed_tools", len(c.exposedTools),
		)
		c.recordEvent(EventKindRouting, "", fmt.Sprintf("catalog has %d tools, switched from %s to %s mode", len(all), prevMode, effectiveMode))
	}
}

func (c *Cell) computeEffectiveMode(totalTools int) config.RoutingMode {
	switch c.cfg.Routing.Mode {
	case config.RoutingModeMeta:
		return config.RoutingModeMeta
	case config.RoutingModeSemantic:
		return config.RoutingModeSemantic
	case config.RoutingModeAuto:
		if totalTools > c.cfg.Routing.MetaThreshold {
			return config.RoutingModeMeta
		}
		return config.RoutingModeDirect
	default:
		return config.RoutingModeDirect
	}
}

func (c *Cell) registerCoreMetaToolsLocked() {
	// 1. search_tools: discover matching tools and schemas from the full catalog.
	c.server.AddTool(
		&mcp.Tool{
			Name: metaToolSearch,
			Description: "Search all connected downstream MCP tools by natural-language intent or keywords. " +
				"Returns ranked tools with descriptions and input schemas so you can invoke them via execute_tool or bind them dynamically.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{
						"type":        "string",
						"description": "Natural-language task intent or keywords (empty returns top tools alphabetically).",
					},
					"limit": map[string]any{
						"type":        "integer",
						"description": "Maximum number of matching tools to return (default: routing.top_k).",
					},
					"server": map[string]any{
						"type":        "string",
						"description": "Optional downstream server name filter.",
					},
					"include_schema": map[string]any{
						"type":        "boolean",
						"description": "Include full JSON inputSchema for each returned tool (default: true).",
					},
					"auto_bind": map[string]any{
						"type":        "boolean",
						"description": "If true, dynamically bind the matched tools directly into tools/list.",
					},
				},
			},
		},
		c.handleSearchTools,
	)

	// 2. execute_tool: invoke any tool in the catalog through homeostasis/circuit breaking.
	c.server.AddTool(
		&mcp.Tool{
			Name: metaToolExecute,
			Description: "Execute any downstream MCP tool by its qualified name ({server}__{tool}) discovered via search_tools, " +
				"forwarding arguments through Cell-MCP circuit breaking, fault isolation, and Zero-Copy Data Plane.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"name"},
				"properties": map[string]any{
					"name": map[string]any{
						"type":        "string",
						"description": "Qualified tool name (e.g. 'github__create_issue').",
					},
					"arguments": map[string]any{
						"type":        "object",
						"description": "JSON object of arguments matching the target tool's inputSchema.",
					},
				},
			},
		},
		c.handleExecuteTool,
	)
}

func (c *Cell) registerBindToolLocked() {
	// 3. bind_tools: dynamically promote intent-matched top-K tools into upstream tools/list.
	c.server.AddTool(
		&mcp.Tool{
			Name: metaToolBind,
			Description: "Dynamically bind the top-K most relevant downstream tools for the current task intent directly into tools/list " +
				"(broadcasting notifications/tools/list_changed) to keep the active context window compact.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"intent"},
				"properties": map[string]any{
					"intent": map[string]any{
						"type":        "string",
						"description": "Description of the user's current task or intent.",
					},
					"top_k": map[string]any{
						"type":        "integer",
						"description": "Number of top tools to bind (default: routing.top_k).",
					},
					"server": map[string]any{
						"type":        "string",
						"description": "Optional downstream server filter.",
					},
				},
			},
		},
		c.handleBindTools,
	)
}

type searchToolsInput struct {
	Query         string `json:"query"`
	Limit         int    `json:"limit"`
	Server        string `json:"server"`
	IncludeSchema *bool  `json:"include_schema"`
	AutoBind      bool   `json:"auto_bind"`
}

type searchToolMatch struct {
	Name         string   `json:"name"`
	Server       string   `json:"server"`
	OriginalName string   `json:"original_name"`
	Description  string   `json:"description"`
	Score        float64  `json:"score"`
	MatchedTerms []string `json:"matched_terms,omitempty"`
	InputSchema  any      `json:"input_schema,omitempty"`
}

func (c *Cell) handleSearchTools(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var in searchToolsInput
	if req != nil && req.Params != nil && len(req.Params.Arguments) > 0 {
		if err := json.Unmarshal(req.Params.Arguments, &in); err != nil {
			return toolErrorResult(fmt.Errorf("invalid search_tools arguments: %w", err)), nil
		}
	}

	limit := in.Limit
	if limit <= 0 {
		limit = c.cfg.Routing.TopK
	}
	if limit > 50 {
		limit = 50
	}
	includeSchema := true
	if in.IncludeSchema != nil {
		includeSchema = *in.IncludeSchema
	}

	ranked := c.reg.RankTools(ctx, in.Query, in.Server, limit)
	matches := make([]searchToolMatch, 0, len(ranked))
	boundNames := make([]string, 0, len(ranked))

	for _, item := range ranked {
		if !c.policy.Allowed(item.Entry.QualifiedName, item.Entry.Tool) {
			continue
		}
		m := searchToolMatch{
			Name:         item.Entry.QualifiedName,
			Server:       item.Entry.ServerName,
			OriginalName: item.Entry.OriginalName,
			Description:  item.Entry.Tool.Description,
			Score:        item.Score,
			MatchedTerms: item.MatchedTerms,
		}
		if includeSchema {
			m.InputSchema = item.Entry.Tool.InputSchema
		}
		matches = append(matches, m)
		boundNames = append(boundNames, item.Entry.QualifiedName)
	}

	if in.AutoBind {
		c.setBoundTools(boundNames)
	}

	totalTools, _, _ := c.reg.Counts()
	resp := map[string]any{
		"query":                  in.Query,
		"total_catalog_tools":    totalTools,
		"effective_routing_mode": c.effectiveRoutingModeSnapshot(),
		"auto_bound":             in.AutoBind,
		"matches":                matches,
	}
	raw, err := json.MarshalIndent(resp, "", "  ")
	if err != nil {
		return toolErrorResult(err), nil
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}},
	}, nil
}

type executeToolInput struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

func (c *Cell) handleExecuteTool(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var in executeToolInput
	if req == nil || req.Params == nil || len(req.Params.Arguments) == 0 {
		return toolErrorResult(fmt.Errorf("execute_tool requires a non-empty 'name' parameter")), nil
	}
	if err := json.Unmarshal(req.Params.Arguments, &in); err != nil {
		return toolErrorResult(fmt.Errorf("invalid execute_tool arguments: %w", err)), nil
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		return toolErrorResult(fmt.Errorf("execute_tool requires 'name'")), nil
	}
	if in.Name == metaToolExecute || in.Name == metaToolSearch || in.Name == metaToolBind {
		return toolErrorResult(fmt.Errorf("cannot recursively invoke meta-tool %q via execute_tool", in.Name)), nil
	}

	forwarded := &mcp.CallToolRequest{
		Session: req.Session,
		Params: &mcp.CallToolParamsRaw{
			Name:      in.Name,
			Arguments: in.Arguments,
		},
	}
	return c.routeToolCall(c.withDataOwner(ctx, req), in.Name, forwarded)
}

type bindToolsInput struct {
	Intent string `json:"intent"`
	TopK   int    `json:"top_k"`
	Server string `json:"server"`
}

func (c *Cell) handleBindTools(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var in bindToolsInput
	if req != nil && req.Params != nil && len(req.Params.Arguments) > 0 {
		if err := json.Unmarshal(req.Params.Arguments, &in); err != nil {
			return toolErrorResult(fmt.Errorf("invalid bind_tools arguments: %w", err)), nil
		}
	}
	in.Intent = strings.TrimSpace(in.Intent)
	if in.Intent == "" {
		return toolErrorResult(fmt.Errorf("bind_tools requires a non-empty 'intent' parameter")), nil
	}

	topK := in.TopK
	if topK <= 0 {
		topK = c.cfg.Routing.TopK
	}
	if topK > 50 {
		topK = 50
	}

	ranked := c.reg.RankTools(ctx, in.Intent, in.Server, topK)
	bound := make([]string, 0, len(ranked))
	type boundSummary struct {
		Name  string  `json:"name"`
		Score float64 `json:"score"`
	}
	summaries := make([]boundSummary, 0, len(ranked))
	for _, r := range ranked {
		if !c.policy.Allowed(r.Entry.QualifiedName, r.Entry.Tool) {
			continue
		}
		bound = append(bound, r.Entry.QualifiedName)
		summaries = append(summaries, boundSummary{Name: r.Entry.QualifiedName, Score: r.Score})
	}

	c.setBoundTools(bound)

	totalTools, _, _ := c.reg.Counts()
	payload := map[string]any{
		"intent":              in.Intent,
		"total_catalog_tools": totalTools,
		"bound_count":         len(bound),
		"bound_tools":         summaries,
	}
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return toolErrorResult(err), nil
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}},
	}, nil
}

func (c *Cell) setBoundTools(names []string) {
	c.exposureMu.Lock()
	c.boundTools = slices.Clone(names)
	c.exposureMu.Unlock()
	c.reconcileExposedTools()
}

func (c *Cell) effectiveRoutingModeSnapshot() config.RoutingMode {
	c.exposureMu.Lock()
	defer c.exposureMu.Unlock()
	if c.effectiveRoutingMode == "" {
		return c.cfg.Routing.Mode
	}
	return c.effectiveRoutingMode
}

func (c *Cell) exposedToolsCountSnapshot() int {
	c.exposureMu.Lock()
	defer c.exposureMu.Unlock()
	return len(c.exposedTools)
}

// clientToolCountSnapshot returns the size of the gateway's tools/list: exposed downstream
// tools plus the gateway's own tools (cell__status, cell__ref_*, search/execute/bind).
func (c *Cell) clientToolCountSnapshot() int {
	n := 0
	if c.cfg.Cell.ShouldExposeCellTools() {
		n++
	}
	if c.cfg.DataPlane.IsEnabled() {
		n += dataPlaneToolCount
	}
	c.exposureMu.Lock()
	defer c.exposureMu.Unlock()
	n += len(c.exposedTools)
	if c.alwaysMetaRegistered {
		n += 2 // search_tools, execute_tool
	}
	if c.metaToolsActive {
		n++ // bind_tools
	}
	return n
}

func matchesAnyPattern(name string, patterns []string) bool {
	for _, pat := range patterns {
		if pat == "" {
			continue
		}
		if pat == name {
			return true
		}
		if ok, err := path.Match(pat, name); err == nil && ok {
			return true
		}
	}
	return false
}
