package cell_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/cell-mcp/cell-mcp/internal/cell"
	"github.com/cell-mcp/cell-mcp/internal/config"
	"github.com/cell-mcp/cell-mcp/internal/membrane"
)

func TestGatewayControlPlaneDualProtocolRegisterDashboardAndToolCall(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Start a gateway Cell with ZERO initial servers configured!
	cfg := config.Default()
	cfg.Cell.Name = "lan-gateway"
	cfg.Upstream = config.UpstreamConfig{
		Transport: config.TransportHTTP,
		Endpoint:  "/mcp",
	}

	gw, err := cell.New(cfg, cell.WithLogger(quietLogger()))
	if err != nil {
		t.Fatalf("cell.New: %v", err)
	}
	if err := gw.Start(ctx); err != nil {
		t.Fatalf("cell.Start: %v", err)
	}
	defer gw.Shutdown()

	handler, err := membrane.BuildUpstreamHTTPHandler(gw.UpstreamOptions(ctx))
	if err != nil {
		t.Fatalf("BuildUpstreamHTTPHandler: %v", err)
	}
	httpGW := httptest.NewServer(handler)
	defer httpGW.Close()

	// 1. Verify embedded Web Dashboard is served at GET /.
	uiResp, err := http.Get(httpGW.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	uiBody, _ := io.ReadAll(uiResp.Body)
	_ = uiResp.Body.Close()
	if uiResp.StatusCode != http.StatusOK || !strings.Contains(string(uiBody), "Cell-MCP Network Gateway") {
		t.Fatalf("unexpected dashboard response: status=%d", uiResp.StatusCode)
	}

	// 2. Spin up a remote MCP server on the network and self-register it via POST /api/v1/register!
	billingSrv := newTestMCPServer("billing")
	httpBilling := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return billingSrv }, nil))
	defer httpBilling.Close()

	regBody := `{"name":"billing","transport":"http","url":"` + httpBilling.URL + `"}`
	regResp, err := http.Post(httpGW.URL+"/api/v1/register", "application/json", strings.NewReader(regBody))
	if err != nil {
		t.Fatalf("POST /api/v1/register: %v", err)
	}
	_ = regResp.Body.Close()
	if regResp.StatusCode != http.StatusAccepted {
		t.Fatalf("register status = %d, want 202", regResp.StatusCode)
	}

	// 3. Connect BOTH a Streamable HTTP client (/mcp) AND a Legacy SSE client (/sse) to the SAME gateway!
	streamClient := mcp.NewClient(&mcp.Implementation{Name: "stream-client", Version: "1.0"}, nil)
	streamSess, err := streamClient.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: httpGW.URL + "/mcp"}, nil)
	if err != nil {
		t.Fatalf("Streamable HTTP connect: %v", err)
	}
	defer streamSess.Close()

	sseClient := mcp.NewClient(&mcp.Implementation{Name: "sse-client", Version: "1.0"}, nil)
	sseSess, err := sseClient.Connect(ctx, &mcp.SSEClientTransport{Endpoint: httpGW.URL + "/sse"}, nil)
	if err != nil {
		t.Fatalf("Legacy SSE connect: %v", err)
	}
	defer sseSess.Close()

	waitForTool(t, ctx, streamSess, "billing__echo", true)
	waitForTool(t, ctx, sseSess, "billing__echo", true)

	// Invoke via Streamable HTTP client.
	res1, err := streamSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "billing__echo",
		Arguments: map[string]any{"text": "via-http"},
	})
	if err != nil || res1.IsError || res1.Content[0].(*mcp.TextContent).Text != "billing:via-http" {
		t.Fatalf("Streamable HTTP CallTool failed: res=%+v err=%v", res1, err)
	}

	// Invoke via Legacy SSE client on the exact same gateway!
	res2, err := sseSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "billing__echo",
		Arguments: map[string]any{"text": "via-sse"},
	})
	if err != nil || res2.IsError || res2.Content[0].(*mcp.TextContent).Text != "billing:via-sse" {
		t.Fatalf("Legacy SSE CallTool failed: res=%+v err=%v", res2, err)
	}

	// 4. Verify REST Catalog Search API & Live Tool Call API used by the Web Dashboard.
	searchResp, err := http.Get(httpGW.URL + "/api/v1/tools?q=echo")
	if err != nil {
		t.Fatalf("GET /api/v1/tools: %v", err)
	}
	var searchData struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	_ = json.NewDecoder(searchResp.Body).Decode(&searchData)
	_ = searchResp.Body.Close()
	if len(searchData.Tools) == 0 || searchData.Tools[0].Name != "billing__echo" {
		t.Fatalf("unexpected /api/v1/tools result: %+v", searchData)
	}

	callPayload := bytes.NewBufferString(`{"name":"billing__echo","arguments":{"text":"via-ui"}}`)
	callResp, err := http.Post(httpGW.URL+"/api/v1/tools/call", "application/json", callPayload)
	if err != nil {
		t.Fatalf("POST /api/v1/tools/call: %v", err)
	}
	callBody, _ := io.ReadAll(callResp.Body)
	_ = callResp.Body.Close()
	if callResp.StatusCode != http.StatusOK || !strings.Contains(string(callBody), "billing:via-ui") {
		t.Fatalf("unexpected /api/v1/tools/call response: status=%d body=%s", callResp.StatusCode, string(callBody))
	}

	// 5. Unregister via DELETE /api/v1/register/billing -> tool disappears from gateway!
	delReq, _ := http.NewRequestWithContext(ctx, http.MethodDelete, httpGW.URL+"/api/v1/register/billing", nil)
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil {
		t.Fatalf("DELETE /api/v1/register/billing: %v", err)
	}
	_ = delResp.Body.Close()
	if delResp.StatusCode != http.StatusOK {
		t.Fatalf("unregister status = %d, want 200", delResp.StatusCode)
	}

	waitForTool(t, ctx, streamSess, "billing__echo", false)
}
