package cell_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/cell"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/discovery"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/membrane"
)

// chanProvider is a test discovery provider whose events are pushed by the test.
type chanProvider struct {
	name string
	ch   chan discovery.Event
}

func (p *chanProvider) Name() string { return p.name }
func (p *chanProvider) Start(context.Context) (<-chan discovery.Event, error) {
	return p.ch, nil
}

func (p *chanProvider) add(srv config.ServerConfig) {
	p.ch <- discovery.Event{Type: discovery.EventAdded, Source: p.name, Server: srv}
}

func sourceOf(c *cell.Cell, name string) string {
	for _, o := range c.Status().Organelles {
		if o.Name == name {
			return o.Source
		}
	}
	return ""
}

func waitSource(t *testing.T, c *cell.Cell, name, want string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if sourceOf(c, name) == want {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("server %q: source=%q, want %q", name, sourceOf(c, name), want)
}

// settle gives the provider goroutine time to process queued events.
func settle() { time.Sleep(300 * time.Millisecond) }

func TestNameConflictLowerTrustSourcesCannotReplaceServers(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	trusted := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return newTestMCPServer("github") }, nil))
	defer trusted.Close()

	docker := &chanProvider{name: "docker", ch: make(chan discovery.Event, 8)}
	portscan := &chanProvider{name: "portscan", ch: make(chan discovery.Event, 8)}

	cfg := config.Default()
	cfg.Servers = []config.ServerConfig{{Name: "github", Transport: config.TransportHTTP, URL: trusted.URL}}
	c, err := cell.New(cfg, cell.WithLogger(quietLogger()), cell.WithDiscoveryProviders(docker, portscan))
	if err != nil {
		t.Fatalf("cell.New: %v", err)
	}
	if err := c.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer c.Shutdown()
	waitSource(t, c, "github", "static")

	// 1. Network discovery cannot take over a configured server name.
	docker.add(config.ServerConfig{Name: "github", Transport: config.TransportHTTP, URL: "http://127.0.0.1:1/mcp"})
	settle()
	if got := sourceOf(c, "github"); got != "static" {
		t.Fatalf("docker replaced configured server: source=%q", got)
	}

	// 2. The register API is rejected synchronously with a conflict error.
	err = c.RegisterServer(config.ServerConfig{Name: "github", Transport: config.TransportHTTP, URL: "http://127.0.0.1:2/mcp"}, 0)
	if !errors.Is(err, membrane.ErrConflict) {
		t.Fatalf("RegisterServer conflict: got %v, want ErrConflict", err)
	}
	if got := sourceOf(c, "github"); got != "static" {
		t.Fatalf("register API replaced configured server: source=%q", got)
	}

	// 3. Equal-tier sources do not steal each other's names (first one wins).
	docker.add(config.ServerConfig{Name: "shared", Transport: config.TransportHTTP, URL: "http://127.0.0.1:3/mcp"})
	waitSource(t, c, "shared", "docker")
	portscan.add(config.ServerConfig{Name: "shared", Transport: config.TransportHTTP, URL: "http://127.0.0.1:4/mcp"})
	settle()
	if got := sourceOf(c, "shared"); got != "docker" {
		t.Fatalf("portscan replaced docker-owned server: source=%q", got)
	}

	// 4. The owning source can still update its own server.
	docker.add(config.ServerConfig{Name: "shared", Transport: config.TransportHTTP, URL: "http://127.0.0.1:5/mcp"})
	settle()
	if got := sourceOf(c, "shared"); got != "docker" {
		t.Fatalf("owner update lost ownership: source=%q", got)
	}

	// 5. A more trusted source may take over a name from a less trusted one.
	if err := c.AttachServer(config.ServerConfig{Name: "shared", Transport: config.TransportHTTP, URL: "http://127.0.0.1:6/mcp"}); err != nil {
		t.Fatalf("AttachServer (manual) over docker: %v", err)
	}
	waitSource(t, c, "shared", "manual")
}

func TestRegisterAPIReturnsConflictStatus(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cfg := config.Default()
	cfg.Upstream = config.UpstreamConfig{Transport: config.TransportHTTP, Endpoint: "/mcp", AuthToken: "tok"}
	cfg.Servers = []config.ServerConfig{{Name: "github", Transport: config.TransportHTTP, URL: "http://127.0.0.1:1/mcp"}}
	c, err := cell.New(cfg, cell.WithLogger(quietLogger()))
	if err != nil {
		t.Fatalf("cell.New: %v", err)
	}
	if err := c.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer c.Shutdown()
	waitSource(t, c, "github", "static")

	h, err := membrane.BuildUpstreamHTTPHandler(c.UpstreamOptions(ctx))
	if err != nil {
		t.Fatalf("BuildUpstreamHTTPHandler: %v", err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/register",
		strings.NewReader(`{"name":"github","transport":"http","url":"http://127.0.0.1:2/mcp"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST register: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("register over configured name: got %d, want 409", resp.StatusCode)
	}
	if got := sourceOf(c, "github"); got != "static" {
		t.Fatalf("configured server replaced: source=%q", got)
	}
}
