package cell

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
)

// noPingFactory serves an in-process MCP server that answers ping with "method not found",
// like servers that do not implement the optional ping method.
func noPingFactory() TransportFactory {
	return func(cfg config.ServerConfig, _ string, _ *slog.Logger) (mcp.Transport, error) {
		srv := mcp.NewServer(&mcp.Implementation{Name: cfg.Name, Version: "1"}, nil)
		srv.AddTool(&mcp.Tool{Name: "work", InputSchema: map[string]any{"type": "object"}},
			func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return &mcp.CallToolResult{}, nil
			})
		srv.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
			return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
				if method == "ping" {
					return nil, &jsonrpc.Error{Code: jsonrpc.CodeMethodNotFound, Message: "Method not found"}
				}
				return next(ctx, method, req)
			}
		})
		serverT, clientT := mcp.NewInMemoryTransports()
		if _, err := srv.Connect(context.Background(), serverT, nil); err != nil {
			return nil, err
		}
		return clientT, nil
	}
}

func TestPingErrIgnoresMethodNotFoundOnly(t *testing.T) {
	if err := pingErr(nil); err != nil {
		t.Fatalf("nil: %v", err)
	}
	wrapped := errors.Join(errors.New("calling \"ping\""), &jsonrpc.Error{Code: jsonrpc.CodeMethodNotFound})
	if err := pingErr(wrapped); err != nil {
		t.Fatalf("method not found must count as alive: %v", err)
	}
	other := &jsonrpc.Error{Code: jsonrpc.CodeInternalError}
	if err := pingErr(other); err == nil {
		t.Fatal("other JSON-RPC errors must still fail the health check")
	}
	if err := pingErr(context.DeadlineExceeded); err == nil {
		t.Fatal("timeouts must still fail the health check")
	}
}

// A server without ping must stay healthy instead of being restarted by the circuit breaker.
func TestServerWithoutPingStaysHealthy(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cfg := config.Default()
	cfg.Health.CheckInterval = 20 * time.Millisecond
	cfg.Servers = []config.ServerConfig{{Name: "noping", Transport: config.TransportStdio, Command: "noop"}}
	c, err := New(cfg, WithLogger(slog.New(slog.DiscardHandler)), WithTransportFactory(noPingFactory()))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer c.Shutdown()

	org := waitOrganelle(t, c, "noping")
	// Many health intervals: before the fix, three failed pings opened the breaker.
	time.Sleep(400 * time.Millisecond)
	st := org.Status()
	if st.State != StateHealthy || st.Restarts != 0 || st.Breaker.TotalFailures != 0 {
		t.Fatalf("state=%s restarts=%d failures=%d last_error=%q", st.State, st.Restarts, st.Breaker.TotalFailures, st.LastError)
	}
}
