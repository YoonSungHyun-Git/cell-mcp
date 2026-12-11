package cell_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/cell"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
)

func newLargeCatalogServer(name string, totalTools int) *mcp.Server {
	s := mcp.NewServer(
		&mcp.Implementation{Name: name, Version: "0.1.0"},
		&mcp.ServerOptions{
			Capabilities: &mcp.ServerCapabilities{
				Tools: &mcp.ToolCapabilities{ListChanged: true},
			},
		},
	)

	// One pinned tool to test always_expose wildcard matching.
	s.AddTool(&mcp.Tool{
		Name:        "pinned_health",
		Description: "Pinned quick health probe",
		InputSchema: map[string]any{"type": "object"},
	}, func(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "pinned-ok"}}}, nil
	})

	// One high-signal billing tool buried in a large catalog.
	type invoiceIn struct {
		Amount int `json:"amount"`
	}
	mcp.AddTool(s, &mcp.Tool{
		Name:        "create_invoice",
		Description: "Create a customer billing invoice and record payment amount",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in invoiceIn) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf("invoice-created:%d", in.Amount)}},
		}, nil, nil
	})

	// Fill remaining catalog slots with generic telemetry tools.
	for i := 2; i < totalTools; i++ {
		idx := i
		s.AddTool(&mcp.Tool{
			Name:        fmt.Sprintf("sensor_metric_%02d", idx),
			Description: fmt.Sprintf("Read generic telemetry sensor metric channel %d", idx),
			InputSchema: map[string]any{"type": "object"},
		}, func(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf("metric-%d", idx)}},
			}, nil
		})
	}
	return s
}

func TestCellMetaModeContextCompressionAndExecuteTool(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	megaSrv := newLargeCatalogServer("mega", 60)
	httpMega := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return megaSrv }, nil))
	defer httpMega.Close()

	cfg := config.Default()
	cfg.Routing = config.RoutingConfig{
		Mode:         config.RoutingModeMeta,
		TopK:         5,
		AlwaysExpose: []string{"mega__pinned_*"},
	}
	cfg.Servers = []config.ServerConfig{
		{Name: "mega", Transport: config.TransportHTTP, URL: httpMega.URL, Tags: []string{"billing", "erp"}},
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

	upClient := mcp.NewClient(&mcp.Implementation{Name: "meta-client", Version: "0.3"}, nil)
	clientSession, err := upClient.Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer clientSession.Close()

	// 1. Verify tools/list is compressed (meta-tools + built-in cell/dataplane tools + 1 pinned tool, NOT 60 tools!).
	listRes, err := clientSession.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	toolSet := make(map[string]bool, len(listRes.Tools))
	for _, tool := range listRes.Tools {
		toolSet[tool.Name] = true
	}
	for _, want := range []string{"search_tools", "execute_tool", "bind_tools", "cell__status", "mega__pinned_health"} {
		if !toolSet[want] {
			t.Fatalf("missing expected compressed-mode tool %q in %v", want, toolSet)
		}
	}
	if toolSet["mega__create_invoice"] || toolSet["mega__sensor_metric_02"] {
		t.Fatalf("expected unpinned catalog tools to be hidden in meta mode, got %v", toolSet)
	}
	if len(listRes.Tools) >= 15 {
		t.Fatalf("expected compressed tool surface << 60 tools, got %d", len(listRes.Tools))
	}

	snap := c.Status()
	if snap.TotalTools != 60 || snap.ExposedTools != 1 || snap.EffectiveRoutingMode != config.RoutingModeMeta {
		t.Fatalf("unexpected status snapshot: %+v", snap)
	}

	// 2. Call search_tools to find the billing tool inside the 60-tool catalog.
	searchRes, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "search_tools",
		Arguments: map[string]any{
			"query": "billing invoice payment",
			"limit": 3,
		},
	})
	if err != nil || searchRes.IsError {
		t.Fatalf("search_tools failed: res=%+v err=%v", searchRes, err)
	}
	var searchPayload struct {
		TotalCatalogTools int `json:"total_catalog_tools"`
		Matches           []struct {
			Name        string  `json:"name"`
			Score       float64 `json:"score"`
			InputSchema any     `json:"input_schema"`
		} `json:"matches"`
	}
	if err := json.Unmarshal([]byte(searchRes.Content[0].(*mcp.TextContent).Text), &searchPayload); err != nil {
		t.Fatalf("unmarshal search_tools result: %v", err)
	}
	if searchPayload.TotalCatalogTools != 60 || len(searchPayload.Matches) == 0 {
		t.Fatalf("unexpected search payload: %+v", searchPayload)
	}
	if searchPayload.Matches[0].Name != "mega__create_invoice" || searchPayload.Matches[0].InputSchema == nil {
		t.Fatalf("expected mega__create_invoice with input_schema first, got %+v", searchPayload.Matches[0])
	}

	// 3. Invoke the hidden tool via execute_tool!
	execRes, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "execute_tool",
		Arguments: map[string]any{
			"name":      "mega__create_invoice",
			"arguments": map[string]any{"amount": 4200},
		},
	})
	if err != nil || execRes.IsError {
		t.Fatalf("execute_tool failed: res=%+v err=%v", execRes, err)
	}
	if got := execRes.Content[0].(*mcp.TextContent).Text; got != "invoice-created:4200" {
		t.Fatalf("execute_tool output = %q, want invoice-created:4200", got)
	}
}

func TestCellSemanticModeDynamicBindTools(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Create two distinct domain MCP servers.
	dbSrv := mcp.NewServer(&mcp.Implementation{Name: "postgres", Version: "0.1"}, nil)
	type sqlIn struct {
		Query string `json:"query"`
	}
	mcp.AddTool(dbSrv, &mcp.Tool{
		Name:        "run_sql",
		Description: "Execute a SQL query against the PostgreSQL database",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in sqlIn) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "sql:" + in.Query}}}, nil, nil
	})
	httpDB := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return dbSrv }, nil))
	defer httpDB.Close()

	gitSrv := mcp.NewServer(&mcp.Implementation{Name: "github", Version: "0.1"}, nil)
	mcp.AddTool(gitSrv, &mcp.Tool{
		Name:        "create_pr",
		Description: "Open a new GitHub pull request on a git repository",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ map[string]any) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "pr-opened"}}}, nil, nil
	})
	httpGit := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return gitSrv }, nil))
	defer httpGit.Close()

	cfg := config.Default()
	cfg.Routing = config.RoutingConfig{
		Mode: config.RoutingModeSemantic,
		TopK: 1,
	}
	cfg.Servers = []config.ServerConfig{
		{Name: "postgres", Transport: config.TransportHTTP, URL: httpDB.URL, Tags: []string{"sql", "database"}},
		{Name: "github", Transport: config.TransportHTTP, URL: httpGit.URL, Tags: []string{"git", "scm"}},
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

	notifyCh := make(chan struct{}, 20)
	serverT, clientT := mcp.NewInMemoryTransports()
	serverSession, err := c.Server().Connect(ctx, serverT, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer serverSession.Close()

	upClient := mcp.NewClient(
		&mcp.Implementation{Name: "semantic-client", Version: "0.3"},
		&mcp.ClientOptions{
			ToolListChangedHandler: func(context.Context, *mcp.ToolListChangedRequest) {
				select {
				case notifyCh <- struct{}{}:
				default:
				}
			},
		},
	)
	clientSession, err := upClient.Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer clientSession.Close()

	// Initially neither downstream tool is directly exposed.
	waitForTool(t, ctx, clientSession, "postgres__run_sql", false)
	waitForTool(t, ctx, clientSession, "github__create_pr", false)

	// Bind SQL intent -> postgres__run_sql becomes natively bound in tools/list!
	bindRes, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "bind_tools",
		Arguments: map[string]any{"intent": "query database with sql", "top_k": 1},
	})
	if err != nil || bindRes.IsError {
		t.Fatalf("bind_tools failed: res=%+v err=%v", bindRes, err)
	}
	select {
	case <-notifyCh:
	case <-time.After(3 * time.Second):
		t.Fatal("expected notifications/tools/list_changed after bind_tools")
	}
	waitForTool(t, ctx, clientSession, "postgres__run_sql", true)
	waitForTool(t, ctx, clientSession, "github__create_pr", false)

	// Directly invoke the newly bound native tool.
	sqlRes, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "postgres__run_sql",
		Arguments: map[string]any{"query": "SELECT 1"},
	})
	if err != nil || sqlRes.IsError {
		t.Fatalf("direct call to bound tool failed: res=%+v err=%v", sqlRes, err)
	}
	if got := sqlRes.Content[0].(*mcp.TextContent).Text; got != "sql:SELECT 1" {
		t.Fatalf("got %q, want sql:SELECT 1", got)
	}

	// Switch task intent to GitHub PR -> postgres__run_sql unbinds and github__create_pr binds!
	_, err = clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "bind_tools",
		Arguments: map[string]any{"intent": "open pull request on git repository", "top_k": 1},
	})
	if err != nil {
		t.Fatalf("second bind_tools failed: %v", err)
	}
	waitForTool(t, ctx, clientSession, "github__create_pr", true)
	waitForTool(t, ctx, clientSession, "postgres__run_sql", false)
}

func TestCellAutoModeAdaptiveThresholdSwitching(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	smallSrv := newLargeCatalogServer("small", 3)
	httpSmall := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return smallSrv }, nil))
	defer httpSmall.Close()

	burstSrv := newLargeCatalogServer("burst", 8)
	httpBurst := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return burstSrv }, nil))
	defer httpBurst.Close()

	cfg := config.Default()
	cfg.Routing = config.RoutingConfig{
		Mode:          config.RoutingModeAuto,
		MetaThreshold: 5,
		TopK:          5,
	}
	cfg.Servers = []config.ServerConfig{
		{Name: "small", Transport: config.TransportHTTP, URL: httpSmall.URL},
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

	upClient := mcp.NewClient(&mcp.Implementation{Name: "auto-client", Version: "0.3"}, nil)
	clientSession, err := upClient.Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer clientSession.Close()

	// 1. 3 tools <= threshold(5) -> Direct mode! (search_tools/execute_tool stay always-on; bind_tools is off)
	waitForTool(t, ctx, clientSession, "small__create_invoice", true)
	waitForTool(t, ctx, clientSession, "search_tools", true)
	waitForTool(t, ctx, clientSession, "bind_tools", false)
	if mode := c.Status().EffectiveRoutingMode; mode != config.RoutingModeDirect {
		t.Fatalf("mode = %s, want direct", mode)
	}

	// 2. Attach burst server (3 + 8 = 11 > 5) -> Auto-compresses to Meta mode!
	if err := c.AttachServer(config.ServerConfig{
		Name:      "burst",
		Transport: config.TransportHTTP,
		URL:       httpBurst.URL,
	}); err != nil {
		t.Fatalf("AttachServer burst: %v", err)
	}
	waitForTool(t, ctx, clientSession, "bind_tools", true)
	waitForTool(t, ctx, clientSession, "execute_tool", true)
	waitForTool(t, ctx, clientSession, "small__create_invoice", false)
	if mode := c.Status().EffectiveRoutingMode; mode != config.RoutingModeMeta {
		t.Fatalf("mode = %s, want meta after crossing threshold", mode)
	}

	// 3. Detach burst server (back to 3 <= 5) -> Auto-expands back to Direct mode!
	if err := c.DetachServer("burst"); err != nil {
		t.Fatalf("DetachServer burst: %v", err)
	}
	waitForTool(t, ctx, clientSession, "small__create_invoice", true)
	waitForTool(t, ctx, clientSession, "bind_tools", false)
	if mode := c.Status().EffectiveRoutingMode; mode != config.RoutingModeDirect {
		t.Fatalf("mode = %s, want direct after dropping below threshold", mode)
	}
}
