package cell_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/cell"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/discovery"
)

// flakyServer serves MCP only while up is true; otherwise it answers 503.
func flakyServer(up *atomic.Bool) *httptest.Server {
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return newTestMCPServer("flaky") }, nil)
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !up.Load() {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		h.ServeHTTP(w, r)
	}))
}

func organelleStatus(c *cell.Cell, name string) (cell.OrganelleStatus, bool) {
	for _, o := range c.Status().Organelles {
		if o.Name == name {
			return o, true
		}
	}
	return cell.OrganelleStatus{}, false
}

func waitState(t *testing.T, c *cell.Cell, name string, want cell.OrganelleState) cell.OrganelleStatus {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if st, ok := organelleStatus(c, name); ok && st.State == want {
			return st
		}
		time.Sleep(20 * time.Millisecond)
	}
	st, _ := organelleStatus(c, name)
	t.Fatalf("server %q: state=%s, want %s", name, st.State, want)
	return st
}

func maxRetriesConfig() *config.CellConfig {
	cfg := config.Default()
	cfg.Health.Restart = config.RestartConfig{InitialBackoff: time.Millisecond, MaxBackoff: time.Millisecond, MaxRetries: 1}
	cfg.Health.ConnectTimeout = 2 * time.Second
	return cfg
}

func TestStoppedServerRestartsWhenRediscovered(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var up atomic.Bool
	srv := flakyServer(&up)
	defer srv.Close()

	provider := &chanProvider{name: "docker", ch: make(chan discovery.Event, 4)}
	c, err := cell.New(maxRetriesConfig(), cell.WithLogger(quietLogger()), cell.WithDiscoveryProviders(provider))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer c.Shutdown()

	srvCfg := config.ServerConfig{Name: "flaky", Transport: config.TransportHTTP, URL: srv.URL}
	provider.add(srvCfg)
	if st := waitState(t, c, "flaky", cell.StateStopped); !st.Exhausted {
		t.Fatalf("stopped after max_retries should report exhausted: %+v", st)
	}

	up.Store(true)
	provider.add(srvCfg) // same config, discovered again
	if st := waitState(t, c, "flaky", cell.StateHealthy); st.Exhausted || st.ToolCount == 0 {
		t.Fatalf("rediscovered server should reconnect: %+v", st)
	}
}

func TestRetryServerRestartsStoppedServer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var up atomic.Bool
	srv := flakyServer(&up)
	defer srv.Close()

	cfg := maxRetriesConfig()
	cfg.Servers = []config.ServerConfig{{Name: "flaky", Transport: config.TransportHTTP, URL: srv.URL}}
	c, err := cell.New(cfg, cell.WithLogger(quietLogger()))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer c.Shutdown()

	waitState(t, c, "flaky", cell.StateStopped)
	up.Store(true)
	if err := c.RetryServer("flaky"); err != nil {
		t.Fatalf("RetryServer on a stopped server: %v", err)
	}
	if st := waitState(t, c, "flaky", cell.StateHealthy); st.Source != "static" {
		t.Fatalf("restart must keep the source: %+v", st)
	}
}
