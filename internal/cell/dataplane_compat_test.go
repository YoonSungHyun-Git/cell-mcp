package cell_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/cell"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
)

// startCellWithServer starts a Cell in front of one downstream server named "down" and
// returns an upstream go-sdk client session connected to it.
func startCellWithServer(t *testing.T, ctx context.Context, down *mcp.Server, tune func(*config.DataPlaneConfig)) *mcp.ClientSession {
	t.Helper()
	httpDown := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return down }, nil))
	t.Cleanup(httpDown.Close)

	cfg := config.Default()
	cfg.DataPlane.ThresholdBytes = 1024
	if tune != nil {
		tune(&cfg.DataPlane)
	}
	cfg.Servers = []config.ServerConfig{{Name: "down", Transport: config.TransportHTTP, URL: httpDown.URL}}

	c, err := cell.New(cfg, cell.WithLogger(quietLogger()))
	if err != nil {
		t.Fatalf("cell.New: %v", err)
	}
	if err := c.Start(ctx); err != nil {
		t.Fatalf("cell.Start: %v", err)
	}
	t.Cleanup(c.Shutdown)
	c.WaitInitialSync(ctx, 5*time.Second)

	serverT, clientT := mcp.NewInMemoryTransports()
	serverSession, err := c.Server().Connect(ctx, serverT, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	t.Cleanup(func() { _ = serverSession.Close() })

	upClient := mcp.NewClient(&mcp.Implementation{Name: "compat-agent", Version: "1.0"}, nil)
	cs, err := upClient.Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func isHandleCard(c mcp.Content) bool {
	tc, ok := c.(*mcp.TextContent)
	return ok && strings.Contains(tc.Text, `"_cell_zero_copy_handle"`)
}

type reportRow struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

type reportOut struct {
	Rows []reportRow `json:"rows"`
}

func bigReport() reportOut {
	out := reportOut{Rows: make([]reportRow, 400)}
	for i := range out.Rows {
		out.Rows[i] = reportRow{ID: i, Name: strings.Repeat("x", 20)}
	}
	return out
}

func newReportServer() *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "down", Version: "1.0"}, nil)
	// The typed handler makes the SDK declare an outputSchema and send both structuredContent
	// and its JSON text serialization.
	mcp.AddTool(srv, &mcp.Tool{Name: "report", Description: "Large structured report"},
		func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, reportOut, error) {
			return nil, bigReport(), nil
		})
	return srv
}

// validateStructuredOutput does what an output-validating MCP client does: a tool that
// declares an outputSchema must return structuredContent that conforms to it.
func validateStructuredOutput(t *testing.T, ctx context.Context, cs *mcp.ClientSession, toolName string, res *mcp.CallToolResult) error {
	t.Helper()
	tools, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	var tool *mcp.Tool
	for _, tl := range tools.Tools {
		if tl.Name == toolName {
			tool = tl
		}
	}
	if tool == nil || tool.OutputSchema == nil {
		t.Fatalf("tool %s not listed with an outputSchema", toolName)
	}
	raw, _ := json.Marshal(tool.OutputSchema)
	var schema jsonschema.Schema
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatalf("parse outputSchema: %v", err)
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		t.Fatalf("resolve outputSchema: %v", err)
	}
	if res.StructuredContent == nil {
		return errMissingStructured
	}
	sc, _ := json.Marshal(res.StructuredContent)
	var v any
	if err := json.Unmarshal(sc, &v); err != nil {
		t.Fatalf("decode structuredContent: %v", err)
	}
	return resolved.Validate(v)
}

var errMissingStructured = errors.New("tool declares an outputSchema but the result has no structuredContent")

// Issue #17: by default a tool with an outputSchema is not spilled, so a validating client
// still gets structuredContent that matches the schema.
func TestOutputSchemaToolResultPassesValidationByDefault(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cs := startCellWithServer(t, ctx, newReportServer(), nil)

	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "down__report"})
	if err != nil || res.IsError {
		t.Fatalf("down__report failed: res=%+v err=%v", res, err)
	}
	if err := validateStructuredOutput(t, ctx, cs, "down__report", res); err != nil {
		t.Fatalf("structured output validation failed: %v", err)
	}
	for _, c := range res.Content {
		if isHandleCard(c) {
			t.Fatalf("result of a tool with an outputSchema was spilled by default")
		}
	}
	if tc, ok := res.Content[0].(*mcp.TextContent); !ok || len(tc.Text) < 1024 {
		t.Fatalf("expected the full text payload to pass through")
	}
}

// With dataplane.spill_structured the result spills; the structured payload equals the
// spilled text, so it is stored once and the large structuredContent is dropped.
func TestOutputSchemaToolResultSpillsWhenOptedIn(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cs := startCellWithServer(t, ctx, newReportServer(), func(d *config.DataPlaneConfig) { d.SpillStructured = true })

	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "down__report"})
	if err != nil || res.IsError {
		t.Fatalf("down__report failed: res=%+v err=%v", res, err)
	}
	if len(res.Content) != 1 || !isHandleCard(res.Content[0]) {
		t.Fatalf("expected one handle card, got %d content items", len(res.Content))
	}
	if res.StructuredContent != nil {
		t.Fatalf("large structuredContent should be replaced by the handle card")
	}
	assertHandleCount(t, ctx, cs, 1)
}

// Issue #17: structuredContent counts toward the spill threshold even when the text is small.
func TestLargeStructuredContentSpillsWithoutOutputSchema(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	srv := mcp.NewServer(&mcp.Implementation{Name: "down", Version: "1.0"}, nil)
	srv.AddTool(&mcp.Tool{Name: "rows", InputSchema: map[string]any{"type": "object"}},
		func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content:           []mcp.Content{&mcp.TextContent{Text: "400 rows"}},
				StructuredContent: bigReport(),
			}, nil
		})
	cs := startCellWithServer(t, ctx, srv, nil)

	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "down__rows"})
	if err != nil || res.IsError {
		t.Fatalf("down__rows failed: res=%+v err=%v", res, err)
	}
	if res.StructuredContent != nil {
		t.Fatalf("large structuredContent should have been spilled")
	}
	if len(res.Content) != 2 || res.Content[0].(*mcp.TextContent).Text != "400 rows" || !isHandleCard(res.Content[1]) {
		t.Fatalf("expected the small text plus a handle card, got %+v", res.Content)
	}
	assertHandleCount(t, ctx, cs, 1)
}

func assertHandleCount(t *testing.T, ctx context.Context, cs *mcp.ClientSession, want int) {
	t.Helper()
	listRes, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "cell__ref_list"})
	if err != nil || listRes.IsError {
		t.Fatalf("cell__ref_list failed: res=%+v err=%v", listRes, err)
	}
	var list struct {
		Handles []json.RawMessage `json:"handles"`
	}
	if err := json.Unmarshal([]byte(listRes.Content[0].(*mcp.TextContent).Text), &list); err != nil {
		t.Fatalf("decode cell__ref_list: %v", err)
	}
	if len(list.Handles) != want {
		t.Fatalf("handles = %d, want %d", len(list.Handles), want)
	}
}

func newImageServer(img []byte) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "down", Version: "1.0"}, nil)
	srv.AddTool(&mcp.Tool{Name: "screenshot", InputSchema: map[string]any{"type": "object"}},
		func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.ImageContent{Data: img, MIMEType: "image/png"}}}, nil
		})
	return srv
}

// Issue #18: images pass through as ImageContent unless dataplane.spill_images is set, and
// dataplane.image_threshold_bytes overrides threshold_bytes for images.
func TestImageContentSpillSettings(t *testing.T) {
	img := bytes.Repeat([]byte{0x89, 0x50, 0x4e, 0x47}, 16<<10) // 64 KiB, a normal screenshot size
	cases := []struct {
		name      string
		tune      func(*config.DataPlaneConfig)
		wantSpill bool
	}{
		{"default passes through", nil, false},
		{"spill_images spills", func(d *config.DataPlaneConfig) { d.SpillImages = true }, true},
		{"image threshold above image size", func(d *config.DataPlaneConfig) {
			d.SpillImages, d.ImageThresholdBytes = true, 128<<10
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			cs := startCellWithServer(t, ctx, newImageServer(img), tc.tune)

			res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "down__screenshot"})
			if err != nil || res.IsError || len(res.Content) != 1 {
				t.Fatalf("down__screenshot failed: res=%+v err=%v", res, err)
			}
			if tc.wantSpill {
				if !isHandleCard(res.Content[0]) {
					t.Fatalf("expected a handle card, got %T", res.Content[0])
				}
				return
			}
			got, ok := res.Content[0].(*mcp.ImageContent)
			if !ok {
				t.Fatalf("expected ImageContent, got %T", res.Content[0])
			}
			if got.MIMEType != "image/png" || !bytes.Equal(got.Data, img) {
				t.Fatalf("image changed in transit: mime=%s len=%d", got.MIMEType, len(got.Data))
			}
		})
	}
}
