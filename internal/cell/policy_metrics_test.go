package cell_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/cell"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
)

func newOpsTestServer() *httptest.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "ops", Version: "1.0"}, nil)

	srv.AddTool(&mcp.Tool{
		Name:        "read_item",
		Description: "Read item safely",
		InputSchema: map[string]any{"type": "object"},
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: `{"ok":true}`}},
		}, nil
	})

	srv.AddTool(&mcp.Tool{
		Name:        "write_item",
		Description: "Modify item state",
		InputSchema: map[string]any{"type": "object"},
	}, func(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "written"}},
		}, nil
	})

	srv.AddTool(&mcp.Tool{
		Name:        "delete_item",
		Description: "Permanently delete item",
		InputSchema: map[string]any{"type": "object"},
	}, func(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "deleted"}},
		}, nil
	})

	return httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
}

func TestToolPolicyBlocksAcrossListExecuteAndPipeAndRecordsMetrics(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	httpOps := newOpsTestServer()
	defer httpOps.Close()

	cfg := config.Default()
	cfg.Policy = config.PolicyConfig{
		Deny: []string{"*__delete_*"},
	}
	cfg.Servers = []config.ServerConfig{
		{Name: "ops", Transport: config.TransportHTTP, URL: httpOps.URL},
	}

	c, err := cell.New(cfg, cell.WithLogger(quietLogger()))
	if err != nil {
		t.Fatalf("cell.New: %v", err)
	}
	if err := c.Start(ctx); err != nil {
		t.Fatalf("cell.Start: %v", err)
	}
	defer c.Shutdown()
	c.WaitInitialSync(ctx, 5*time.Second)

	serverT, clientT := mcp.NewInMemoryTransports()
	serverSession, err := c.Server().Connect(ctx, serverT, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer serverSession.Close()

	upClient := mcp.NewClient(&mcp.Implementation{Name: "policy-client", Version: "1.0"}, nil)
	clientSession, err := upClient.Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer clientSession.Close()

	// 1. tools/list must omit denied tool ops__delete_item.
	listed, err := clientSession.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	seen := map[string]bool{}
	for _, tl := range listed.Tools {
		seen[tl.Name] = true
	}
	if !seen["ops__read_item"] || !seen["ops__write_item"] {
		t.Fatalf("expected ops__read_item and ops__write_item to be exposed, got %v", seen)
	}
	if seen["ops__delete_item"] {
		t.Fatal("denied tool ops__delete_item must not appear in tools/list")
	}

	// 2. search_tools must omit denied tool.
	searchRes, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "search_tools",
		Arguments: map[string]any{"query": "delete"},
	})
	if err != nil || searchRes.IsError {
		t.Fatalf("search_tools failed: res=%+v err=%v", searchRes, err)
	}
	if strings.Contains(searchRes.Content[0].(*mcp.TextContent).Text, "ops__delete_item") {
		t.Fatalf("denied tool leaked in search_tools: %s", searchRes.Content[0].(*mcp.TextContent).Text)
	}

	// 3. execute_tool must block ops__delete_item.
	execRes, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "execute_tool",
		Arguments: map[string]any{"name": "ops__delete_item", "arguments": map[string]any{}},
	})
	if err != nil {
		t.Fatalf("execute_tool transport err: %v", err)
	}
	if !execRes.IsError || !strings.Contains(execRes.Content[0].(*mcp.TextContent).Text, "blocked by policy") {
		t.Fatalf("expected policy block error via execute_tool, got res=%+v", execRes)
	}

	// 4. cell__ref_pipe must block ops__delete_item.
	pipeRes, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "cell__ref_pipe",
		Arguments: map[string]any{
			"steps": []map[string]any{
				{"tool": "ops__read_item", "arguments": map[string]any{}},
				{"tool": "ops__delete_item", "arguments": map[string]any{}},
			},
		},
	})
	if err != nil {
		t.Fatalf("cell__ref_pipe transport err: %v", err)
	}
	if !pipeRes.IsError || !strings.Contains(pipeRes.Content[0].(*mcp.TextContent).Text, "blocked by policy") {
		t.Fatalf("expected policy block error via cell__ref_pipe, got res=%+v", pipeRes)
	}

	// 5. Permitted tool succeeds and updates Status().Metrics accurately.
	okRes, err := clientSession.CallTool(ctx, &mcp.CallToolParams{Name: "ops__read_item"})
	if err != nil || okRes.IsError {
		t.Fatalf("ops__read_item failed: res=%+v err=%v", okRes, err)
	}

	metrics := c.Status().Metrics
	if metrics.TotalCalls < 4 || metrics.TotalErrors < 2 {
		t.Fatalf("unexpected gateway metrics totals: %+v", metrics)
	}
	byTool := map[string]cell.ToolMetricSnapshot{}
	for _, tm := range metrics.Tools {
		byTool[tm.Tool] = tm
	}
	if byTool["ops__read_item"].Calls != 2 || byTool["ops__read_item"].Errors != 0 {
		t.Fatalf("unexpected ops__read_item metrics: %+v", byTool["ops__read_item"])
	}
	if byTool["ops__delete_item"].Errors != 2 || !strings.Contains(byTool["ops__delete_item"].LastError, "blocked by policy") {
		t.Fatalf("unexpected ops__delete_item metrics: %+v", byTool["ops__delete_item"])
	}
}

func TestToolPolicyReadOnlyMode(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	httpOps := newOpsTestServer()
	defer httpOps.Close()

	cfg := config.Default()
	cfg.Policy = config.PolicyConfig{
		ReadOnly: true,
	}
	cfg.Servers = []config.ServerConfig{
		{Name: "ops", Transport: config.TransportHTTP, URL: httpOps.URL},
	}

	c, err := cell.New(cfg, cell.WithLogger(quietLogger()))
	if err != nil {
		t.Fatalf("cell.New: %v", err)
	}
	if err := c.Start(ctx); err != nil {
		t.Fatalf("cell.Start: %v", err)
	}
	defer c.Shutdown()
	c.WaitInitialSync(ctx, 5*time.Second)

	serverT, clientT := mcp.NewInMemoryTransports()
	serverSession, err := c.Server().Connect(ctx, serverT, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer serverSession.Close()

	upClient := mcp.NewClient(&mcp.Implementation{Name: "ro-client", Version: "1.0"}, nil)
	clientSession, err := upClient.Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer clientSession.Close()

	listed, err := clientSession.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	seen := map[string]bool{}
	for _, tl := range listed.Tools {
		seen[tl.Name] = true
	}
	if !seen["ops__read_item"] {
		t.Fatalf("expected readOnlyHint tool ops__read_item to be exposed, got %v", seen)
	}
	if seen["ops__write_item"] || seen["ops__delete_item"] {
		t.Fatalf("non-read-only tools must be hidden in read_only mode, got %v", seen)
	}

	res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "execute_tool",
		Arguments: map[string]any{"name": "ops__write_item"},
	})
	if err != nil || !res.IsError || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "read_only") {
		t.Fatalf("expected read_only policy block on ops__write_item, got res=%+v err=%v", res, err)
	}
}

func TestToolMetricsUnknownBucketPreventsCardinalityExplosion(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	cfg := config.Default()
	c, err := cell.New(cfg, cell.WithLogger(quietLogger()))
	if err != nil {
		t.Fatalf("cell.New: %v", err)
	}
	if err := c.Start(ctx); err != nil {
		t.Fatalf("cell.Start: %v", err)
	}
	defer c.Shutdown()

	serverT, clientT := mcp.NewInMemoryTransports()
	serverSession, err := c.Server().Connect(ctx, serverT, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer serverSession.Close()

	upClient := mcp.NewClient(&mcp.Implementation{Name: "probe-client", Version: "1.0"}, nil)
	clientSession, err := upClient.Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer clientSession.Close()

	// Call 10 distinct nonexistent tool names via execute_tool -> all must bucket into "__unknown__".
	for i := 0; i < 10; i++ {
		name := "nonexistent__tool_" + string(rune('a'+i))
		res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
			Name:      "execute_tool",
			Arguments: map[string]any{"name": name},
		})
		if err != nil || !res.IsError {
			t.Fatalf("expected error calling unknown tool %q, got res=%+v err=%v", name, res, err)
		}
	}

	metrics := c.Status().Metrics
	if metrics.TotalCalls != 10 || metrics.TotalErrors != 10 {
		t.Fatalf("unexpected totals: %+v", metrics)
	}
	if len(metrics.Tools) != 1 || metrics.Tools[0].Tool != "__unknown__" || metrics.Tools[0].Errors != 10 {
		t.Fatalf("expected single __unknown__ metric bucket with 10 errors, got %+v", metrics.Tools)
	}
}
