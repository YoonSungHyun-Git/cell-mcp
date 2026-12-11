package cell_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/cell"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
)

func connectClient(t *testing.T, ctx context.Context, c *cell.Cell, name string) *mcp.ClientSession {
	t.Helper()
	serverT, clientT := mcp.NewInMemoryTransports()
	ss, err := c.Server().Connect(ctx, serverT, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: name, Version: "1.0"}, nil).Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func toolText(res *mcp.CallToolResult) string {
	if res == nil || len(res.Content) == 0 {
		return ""
	}
	if tc, ok := res.Content[0].(*mcp.TextContent); ok {
		return tc.Text
	}
	return ""
}

func TestZeroCopyHandlesAreScopedToClientSession(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	httpWarehouse, httpAnalytics, _, _ := newWarehouseAndAnalyticsServers(t, 500)
	defer httpWarehouse.Close()
	defer httpAnalytics.Close()

	cfg := config.Default()
	cfg.Servers = []config.ServerConfig{
		{Name: "warehouse", Transport: config.TransportHTTP, URL: httpWarehouse.URL},
		{Name: "analytics", Transport: config.TransportHTTP, URL: httpAnalytics.URL},
	}
	c, err := cell.New(cfg, cell.WithLogger(quietLogger()))
	if err != nil {
		t.Fatalf("cell.New: %v", err)
	}
	if err := c.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer c.Shutdown()
	c.WaitInitialSync(ctx, 5*time.Second)

	alice := connectClient(t, ctx, c, "alice")
	bob := connectClient(t, ctx, c, "bob")

	res, err := alice.CallTool(ctx, &mcp.CallToolParams{Name: "warehouse__export_sales"})
	if err != nil || res.IsError {
		t.Fatalf("export_sales: res=%+v err=%v", res, err)
	}
	var card struct {
		Ref string `json:"ref"`
	}
	if err := json.Unmarshal([]byte(toolText(res)), &card); err != nil || card.Ref == "" {
		t.Fatalf("handle card: %v %q", err, toolText(res))
	}

	// Bob cannot list, inspect, transform or dereference Alice's handle.
	list, err := bob.CallTool(ctx, &mcp.CallToolParams{Name: "cell__ref_list"})
	if err != nil {
		t.Fatalf("bob ref_list: %v", err)
	}
	if strings.Contains(toolText(list), strings.TrimPrefix(card.Ref, "cell-ref://")) {
		t.Fatalf("bob's cell__ref_list exposes alice's handle:\n%s", toolText(list))
	}
	for _, call := range []*mcp.CallToolParams{
		{Name: "cell__ref_inspect", Arguments: map[string]any{"ref": card.Ref}},
		{Name: "cell__ref_transform", Arguments: map[string]any{"ref": card.Ref, "limit": 1}},
		{Name: "analytics__verify_raw", Arguments: map[string]any{"body": card.Ref}},
		{Name: "cell__ref_pipe", Arguments: map[string]any{"steps": []any{
			map[string]any{"tool": "analytics__verify_raw", "arguments": map[string]any{"body": card.Ref}},
		}}},
	} {
		r, err := bob.CallTool(ctx, call)
		if err != nil {
			t.Fatalf("bob %s: %v", call.Name, err)
		}
		if !r.IsError {
			t.Errorf("bob %s with alice's handle must fail, got: %s", call.Name, toolText(r))
		}
	}

	// Alice can still use her own handle.
	own, err := alice.CallTool(ctx, &mcp.CallToolParams{Name: "cell__ref_inspect", Arguments: map[string]any{"ref": card.Ref, "limit": 1}})
	if err != nil || own.IsError {
		t.Fatalf("alice inspect own handle: res=%+v err=%v", own, err)
	}
	list, _ = alice.CallTool(ctx, &mcp.CallToolParams{Name: "cell__ref_list"})
	if !strings.Contains(toolText(list), strings.TrimPrefix(card.Ref, "cell-ref://")) {
		t.Fatalf("alice's cell__ref_list misses her handle:\n%s", toolText(list))
	}
}
