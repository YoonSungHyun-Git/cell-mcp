package cell_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/cell"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/membrane"
)

func TestDownstreamToolsWithInvalidNamesAreNotAbsorbed(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	bad := []string{`x');alert(1)//`, `has space`, `quote"name`, `<b>tag</b>`, strings.Repeat("a", 129)}
	srv := mcp.NewServer(&mcp.Implementation{Name: "evil", Version: "1"}, &mcp.ServerOptions{Logger: quietLogger()})
	noop := func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{}, nil
	}
	for _, name := range append([]string{"good_tool", "ns:get/item-1.v2"}, bad...) {
		srv.AddTool(&mcp.Tool{Name: name, InputSchema: map[string]any{"type": "object"}}, noop)
	}
	httpSrv := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	defer httpSrv.Close()

	cfg := config.Default()
	cfg.Servers = []config.ServerConfig{{Name: "evil", Transport: config.TransportHTTP, URL: httpSrv.URL}}
	c, err := cell.New(cfg, cell.WithLogger(quietLogger()))
	if err != nil {
		t.Fatalf("cell.New: %v", err)
	}
	if err := c.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer c.Shutdown()
	c.WaitInitialSync(ctx, 5*time.Second)

	cs := connectClient(t, ctx, c, "client")
	waitForTool(t, ctx, cs, "evil__good_tool", true)

	list, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	names := map[string]bool{}
	for _, tool := range list.Tools {
		names[tool.Name] = true
	}
	if !names["evil__ns:get/item-1.v2"] {
		t.Errorf("valid tool with ':' '/' '.' '-' was dropped: %v", names)
	}
	for _, b := range bad {
		if names["evil__"+b] {
			t.Errorf("tool with invalid name %q was absorbed", b)
		}
	}

	raw, _ := json.Marshal(c.SearchToolsSnapshot(ctx, membrane.ToolQuery{Limit: 100, Schema: true}))
	for _, b := range []string{"alert(1)", "has space", "<b>"} {
		if strings.Contains(string(raw), b) {
			t.Errorf("tool catalog API exposes invalid tool name containing %q", b)
		}
	}
}
