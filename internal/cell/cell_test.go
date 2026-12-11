package cell_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/cell"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/membrane"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/mesh"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/protocol"
)

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
}

func newTestMCPServer(name string) *mcp.Server {
	s := mcp.NewServer(
		&mcp.Implementation{Name: name, Version: "0.1.0"},
		&mcp.ServerOptions{
			Capabilities: &mcp.ServerCapabilities{
				Tools:     &mcp.ToolCapabilities{ListChanged: true},
				Resources: &mcp.ResourceCapabilities{ListChanged: true},
				Prompts:   &mcp.PromptCapabilities{ListChanged: true},
			},
		},
	)

	type echoIn struct {
		Text string `json:"text"`
	}
	mcp.AddTool(s, &mcp.Tool{
		Name:        "echo",
		Description: "Echo input text",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in echoIn) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: name + ":" + in.Text}},
		}, nil, nil
	})

	s.AddResource(&mcp.Resource{
		URI:      "test://" + name + "/readme",
		Name:     "readme",
		MIMEType: "text/plain",
	}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{
			Contents: []*mcp.ResourceContents{
				{URI: req.Params.URI, MIMEType: "text/plain", Text: "resource-from-" + name},
			},
		}, nil
	})

	s.AddPrompt(&mcp.Prompt{
		Name:        "greet",
		Description: "Greet someone",
		Arguments:   []*mcp.PromptArgument{{Name: "who", Required: true}},
	}, func(ctx context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		return &mcp.GetPromptResult{
			Description: "Greeting from " + name,
			Messages: []*mcp.PromptMessage{
				{Role: "user", Content: &mcp.TextContent{Text: "hello " + req.Params.Arguments["who"] + " from " + name}},
			},
		}, nil
	})

	return s
}

func TestCellMultiplexesHTTPAndSSEDownstreams(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Downstream A: Streamable HTTP
	srvA := newTestMCPServer("alpha")
	httpSrvA := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srvA }, nil))
	defer httpSrvA.Close()

	// Downstream B: Legacy HTTP+SSE
	srvB := newTestMCPServer("beta")
	sseSrvB := httptest.NewServer(mcp.NewSSEHandler(func(*http.Request) *mcp.Server { return srvB }, nil))
	defer sseSrvB.Close()

	cfg := config.Default()
	cfg.Cell.Name = "hub-test"
	cfg.Servers = []config.ServerConfig{
		{Name: "alpha", Transport: config.TransportHTTP, URL: httpSrvA.URL},
		{Name: "beta", Transport: config.TransportSSE, URL: sseSrvB.URL},
	}

	c, err := cell.New(cfg, cell.WithLogger(quietLogger()))
	if err != nil {
		t.Fatalf("cell.New failed: %v", err)
	}
	if err := c.Start(ctx); err != nil {
		t.Fatalf("cell.Start failed: %v", err)
	}
	defer c.Shutdown()

	c.WaitInitialSync(ctx, 5*time.Second)

	// Connect an upstream MCP client via in-memory transport.
	serverT, clientT := mcp.NewInMemoryTransports()
	serverSession, err := c.Server().Connect(ctx, serverT, nil)
	if err != nil {
		t.Fatalf("upstream server connect: %v", err)
	}
	defer serverSession.Close()

	upClient := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.1"}, nil)
	clientSession, err := upClient.Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatalf("upstream client connect: %v", err)
	}
	defer clientSession.Close()

	// 1. Verify merged tools list.
	toolsRes, err := clientSession.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	toolNames := make(map[string]bool)
	for _, tool := range toolsRes.Tools {
		toolNames[tool.Name] = true
	}
	for _, want := range []string{"alpha__echo", "beta__echo", "cell__status"} {
		if !toolNames[want] {
			t.Fatalf("missing expected merged tool %q in %v", want, toolNames)
		}
	}

	// 2. Verify tool call routing to both downstream servers.
	resA, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "alpha__echo",
		Arguments: map[string]any{"text": "hi-http"},
	})
	if err != nil {
		t.Fatalf("CallTool alpha__echo: %v", err)
	}
	if got := resA.Content[0].(*mcp.TextContent).Text; got != "alpha:hi-http" {
		t.Fatalf("alpha__echo = %q, want alpha:hi-http", got)
	}

	resB, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "beta__echo",
		Arguments: map[string]any{"text": "hi-sse"},
	})
	if err != nil {
		t.Fatalf("CallTool beta__echo: %v", err)
	}
	if got := resB.Content[0].(*mcp.TextContent).Text; got != "beta:hi-sse" {
		t.Fatalf("beta__echo = %q, want beta:hi-sse", got)
	}

	// 3. Verify built-in cell__status tool returns valid JSON snapshot.
	statusRes, err := clientSession.CallTool(ctx, &mcp.CallToolParams{Name: "cell__status"})
	if err != nil {
		t.Fatalf("CallTool cell__status: %v", err)
	}
	var snap cell.StatusSnapshot
	if err := json.Unmarshal([]byte(statusRes.Content[0].(*mcp.TextContent).Text), &snap); err != nil {
		t.Fatalf("unmarshaling cell__status output: %v", err)
	}
	if snap.TotalTools != 2 || len(snap.Organelles) != 2 {
		t.Fatalf("unexpected status snapshot: %+v", snap)
	}

	// 4. Verify merged resource read routing.
	wantURI := protocol.QualifyResourceURI("alpha", "test://alpha/readme")
	readRes, err := clientSession.ReadResource(ctx, &mcp.ReadResourceParams{URI: wantURI})
	if err != nil {
		t.Fatalf("ReadResource(%q): %v", wantURI, err)
	}
	if len(readRes.Contents) != 1 || readRes.Contents[0].Text != "resource-from-alpha" {
		t.Fatalf("unexpected resource contents: %+v", readRes.Contents)
	}
	if readRes.Contents[0].URI != wantURI {
		t.Fatalf("returned URI = %q, want %q", readRes.Contents[0].URI, wantURI)
	}

	// 5. Verify merged prompt get routing.
	promptRes, err := clientSession.GetPrompt(ctx, &mcp.GetPromptParams{
		Name:      "beta__greet",
		Arguments: map[string]string{"who": "gopher"},
	})
	if err != nil {
		t.Fatalf("GetPrompt: %v", err)
	}
	if got := promptRes.Messages[0].Content.(*mcp.TextContent).Text; got != "hello gopher from beta" {
		t.Fatalf("GetPrompt text = %q", got)
	}
}

func TestCellDynamicAttachDetachNotifiesUpstream(t *testing.T) {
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

	notifyCh := make(chan struct{}, 10)
	serverT, clientT := mcp.NewInMemoryTransports()
	serverSession, err := c.Server().Connect(ctx, serverT, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer serverSession.Close()

	upClient := mcp.NewClient(
		&mcp.Implementation{Name: "watcher-client", Version: "0.1"},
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

	// Dynamically spin up and attach a brand new downstream server.
	dynSrv := newTestMCPServer("gamma")
	httpDyn := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return dynSrv }, nil))
	defer httpDyn.Close()

	if err := c.AttachServer(config.ServerConfig{
		Name:      "gamma",
		Transport: config.TransportHTTP,
		URL:       httpDyn.URL,
	}); err != nil {
		t.Fatalf("AttachServer: %v", err)
	}

	// Wait for notifications/tools/list_changed.
	select {
	case <-notifyCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for notifications/tools/list_changed on AttachServer")
	}

	// Verify gamma__echo is now exposed.
	waitForTool(t, ctx, clientSession, "gamma__echo", true)

	// Drain any extra notifications before detaching.
	for len(notifyCh) > 0 {
		<-notifyCh
	}

	// Detach gamma and verify tool disappears and notification is emitted.
	if err := c.DetachServer("gamma"); err != nil {
		t.Fatalf("DetachServer: %v", err)
	}

	select {
	case <-notifyCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for notifications/tools/list_changed on DetachServer")
	}
	waitForTool(t, ctx, clientSession, "gamma__echo", false)
}

func TestCellFaultIsolationAndSelfHealingWithStdioSubprocess(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Build mock-mcp binary into a temporary directory to test real stdio child processes.
	binName := "mock-mcp"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	mockBin := filepath.Join(t.TempDir(), binName)
	buildCmd := exec.CommandContext(ctx, "go", "build", "-o", mockBin, "../../cmd/mock-mcp")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("failed to build mock-mcp: %v\n%s", err, string(out))
	}

	cfg := config.Default()
	cfg.Health.CheckInterval = 250 * time.Millisecond
	cfg.Health.Restart.InitialBackoff = 150 * time.Millisecond
	cfg.Health.Restart.MaxBackoff = 500 * time.Millisecond
	cfg.Servers = []config.ServerConfig{
		{
			Name:      "stable",
			Transport: config.TransportStdio,
			Command:   mockBin,
			Args:      []string{"-name", "stable", "-transport", "stdio"},
		},
		{
			Name:      "flaky",
			Transport: config.TransportStdio,
			Command:   mockBin,
			// Crash right after the 1st tool call so we can verify isolation + automatic restart!
			Args: []string{"-name", "flaky", "-transport", "stdio", "-fail-after", "1"},
		},
	}

	c, err := cell.New(cfg, cell.WithLogger(quietLogger()))
	if err != nil {
		t.Fatalf("cell.New: %v", err)
	}
	if err := c.Start(ctx); err != nil {
		t.Fatalf("cell.Start: %v", err)
	}
	defer c.Shutdown()

	c.WaitInitialSync(ctx, 10*time.Second)

	serverT, clientT := mcp.NewInMemoryTransports()
	serverSession, err := c.Server().Connect(ctx, serverT, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer serverSession.Close()

	upClient := mcp.NewClient(&mcp.Implementation{Name: "e2e-client", Version: "0.1"}, nil)
	clientSession, err := upClient.Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer clientSession.Close()

	// Call flaky__echo (this triggers mock-mcp to exit 20ms later).
	res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "flaky__echo",
		Arguments: map[string]any{"message": "before-crash"},
	})
	if err != nil {
		t.Fatalf("flaky__echo before crash: %v", err)
	}
	if got := res.Content[0].(*mcp.TextContent).Text; got != "[flaky] before-crash" {
		t.Fatalf("unexpected output: %q", got)
	}

	// Immediately verify stable__echo keeps working uninterrupted during flaky's crash/restart!
	for i := 0; i < 3; i++ {
		sRes, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
			Name:      "stable__echo",
			Arguments: map[string]any{"message": fmt.Sprintf("still-alive-%d", i)},
		})
		if err != nil || sRes.IsError {
			t.Fatalf("stable organelle affected by flaky crash: res=%+v err=%v", sRes, err)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Wait for homeostasis supervisor to detect the crash and self-heal (restart count >= 1 and StateHealthy).
	deadline := time.Now().Add(10 * time.Second)
	healed := false
	for time.Now().Before(deadline) {
		snap := c.Status()
		for _, org := range snap.Organelles {
			if org.Name == "flaky" && org.Restarts >= 1 && org.State == cell.StateHealthy {
				healed = true
				break
			}
		}
		if healed {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !healed {
		t.Fatalf("flaky organelle did not self-heal in time; status=%+v", c.Status())
	}

	// Verify flaky__echo works again after automatic restart!
	res2, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "flaky__echo",
		Arguments: map[string]any{"message": "after-heal"},
	})
	if err != nil || res2.IsError {
		t.Fatalf("flaky__echo after heal failed: res=%+v err=%v", res2, err)
	}
	if got := res2.Content[0].(*mcp.TextContent).Text; got != "[flaky] after-heal" {
		t.Fatalf("unexpected output after heal: %q", got)
	}
}

func TestCellRecursivePeeringAndLoopGuard(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Leaf MCP server connected to Cell B.
	leafSrv := newTestMCPServer("leaf")
	httpLeaf := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return leafSrv }, nil))
	defer httpLeaf.Close()

	// Cell B (downstream peer cell).
	cfgB := config.Default()
	cfgB.Cell.ID = "cell-b-id"
	cfgB.Cell.Name = "cell-b"
	cfgB.Upstream = config.UpstreamConfig{
		Transport: config.TransportHTTP,
		Endpoint:  "/mcp",
		AuthToken: "mesh-secret",
	}
	cfgB.Servers = []config.ServerConfig{
		{Name: "leaf", Transport: config.TransportHTTP, URL: httpLeaf.URL},
	}
	cellB, err := cell.New(cfgB, cell.WithLogger(quietLogger()))
	if err != nil {
		t.Fatalf("cellB New: %v", err)
	}
	if err := cellB.Start(ctx); err != nil {
		t.Fatalf("cellB Start: %v", err)
	}
	defer cellB.Shutdown()
	cellB.WaitInitialSync(ctx, 5*time.Second)

	handlerB, err := membrane.BuildUpstreamHTTPHandler(membrane.UpstreamOptions{
		Config:     cfgB.Upstream,
		CellID:     cfgB.Cell.ID,
		Server:     cellB.Server(),
		StatusFunc: func() any { return cellB.Status() },
		Logger:     quietLogger(),
	})
	if err != nil {
		t.Fatalf("BuildUpstreamHTTPHandler B: %v", err)
	}
	httpCellB := httptest.NewServer(handlerB)
	defer httpCellB.Close()

	// Verify Loop Guard on Cell B rejects requests already carrying cell-b-id in X-Cell-Hops.
	loopReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, httpCellB.URL+"/mcp", strings.NewReader("{}"))
	loopReq.Header.Set("Authorization", "Bearer mesh-secret")
	loopReq.Header.Set(mesh.HopHeader, "cell-a-id,cell-b-id")
	loopResp, err := http.DefaultClient.Do(loopReq)
	if err != nil {
		t.Fatalf("loop guard request failed: %v", err)
	}
	_ = loopResp.Body.Close()
	if loopResp.StatusCode != http.StatusLoopDetected {
		t.Fatalf("loop guard status = %d, want %d", loopResp.StatusCode, http.StatusLoopDetected)
	}

	// Cell A connects to Cell B recursively as a peer organelle.
	cfgA := config.Default()
	cfgA.Cell.ID = "cell-a-id"
	cfgA.Cell.Name = "cell-a"
	cfgA.Servers = []config.ServerConfig{
		{
			Name:      "peer-b",
			Transport: config.TransportHTTP,
			URL:       httpCellB.URL + "/mcp",
			Headers:   map[string]string{"Authorization": "Bearer mesh-secret"},
			IsPeer:    true,
		},
	}
	cellA, err := cell.New(cfgA, cell.WithLogger(quietLogger()))
	if err != nil {
		t.Fatalf("cellA New: %v", err)
	}
	if err := cellA.Start(ctx); err != nil {
		t.Fatalf("cellA Start: %v", err)
	}
	defer cellA.Shutdown()
	cellA.WaitInitialSync(ctx, 5*time.Second)

	serverT, clientT := mcp.NewInMemoryTransports()
	serverSession, err := cellA.Server().Connect(ctx, serverT, nil)
	if err != nil {
		t.Fatalf("cellA connect: %v", err)
	}
	defer serverSession.Close()

	upClient := mcp.NewClient(&mcp.Implementation{Name: "mesh-client", Version: "0.1"}, nil)
	clientSession, err := upClient.Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatalf("mesh client connect: %v", err)
	}
	defer clientSession.Close()

	// Call peer-b__leaf__echo recursively: Client -> Cell A -> Cell B -> Leaf!
	res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "peer-b__leaf__echo",
		Arguments: map[string]any{"text": "mesh-hop"},
	})
	if err != nil || res.IsError {
		t.Fatalf("recursive peer CallTool failed: res=%+v err=%v", res, err)
	}
	if got := res.Content[0].(*mcp.TextContent).Text; got != "leaf:mesh-hop" {
		t.Fatalf("recursive peer result = %q, want leaf:mesh-hop", got)
	}
}

func waitForTool(t *testing.T, ctx context.Context, session *mcp.ClientSession, name string, wantPresent bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		res, err := session.ListTools(ctx, nil)
		if err == nil {
			found := false
			for _, tool := range res.Tools {
				if tool.Name == name {
					found = true
					break
				}
			}
			if found == wantPresent {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for tool %q present=%v", name, wantPresent)
}
