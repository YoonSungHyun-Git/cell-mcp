package discovery_test

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/discovery"
)

func TestExpandCIDRHostsCapsToSlash24(t *testing.T) {
	hosts30, err := discovery.ExpandCIDRHosts("192.168.10.0/30")
	if err != nil || len(hosts30) != 2 || hosts30[0] != "192.168.10.1" || hosts30[1] != "192.168.10.2" {
		t.Fatalf("ExpandCIDRHosts(/30) = %v, err=%v", hosts30, err)
	}
	hosts16, err := discovery.ExpandCIDRHosts("10.20.30.5/16")
	if err != nil || len(hosts16) != 254 || hosts16[0] != "10.20.30.1" {
		t.Fatalf("expected /16 to cap safely to 254 hosts in /24, got len=%d err=%v", len(hosts16), err)
	}
}

func TestDockerAutoProbeUnlabeledMCPContainer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Spin up an unlabeled Streamable HTTP MCP server to simulate a standard Docker container.
	mcpSrv := mcp.NewServer(&mcp.Implementation{Name: "weather-mcp", Version: "1.0"}, nil)
	mux := http.NewServeMux()
	mux.Handle("/mcp", mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return mcpSrv }, nil))
	liveContainer := httptest.NewServer(mux)
	defer liveContainer.Close()

	_, portStr, _ := net.SplitHostPort(liveContainer.Listener.Addr().String())
	port, _ := strconv.Atoi(portStr)

	// Mock Docker API returning an unlabeled MCP container + a Redis container (must be skipped).
	dockerAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		containers := []discovery.DockerContainer{
			{
				ID:     "aaaabbbbcccc",
				Names:  []string{"/unlabeled-weather"},
				Labels: map[string]string{}, // ZERO cell.mcp labels!
				Ports: []discovery.DockerPortMapping{
					{IP: "0.0.0.0", PrivatePort: 8080, PublicPort: port, Type: "tcp"},
				},
			},
			{
				ID:     "dddd00001111",
				Names:  []string{"/redis"},
				Labels: map[string]string{},
				Ports: []discovery.DockerPortMapping{
					{IP: "0.0.0.0", PrivatePort: 6379, PublicPort: 6379, Type: "tcp"},
				},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(containers)
	}))
	defer dockerAPI.Close()

	autoProbe := true
	lister := discovery.NewDockerHTTPLister(dockerAPI.URL, dockerAPI.Client())
	p := discovery.NewDockerProvider(config.DockerScanConfig{
		Enabled:      true,
		AutoProbe:    &autoProbe,
		DefaultHost:  "127.0.0.1",
		ScanInterval: 150 * time.Millisecond,
	}, lister, quietLogger())

	ch, err := p.Start(ctx)
	if err != nil {
		t.Fatalf("DockerProvider.Start: %v", err)
	}

	ev := waitEvent(t, ch, 4*time.Second)
	if ev.Type != discovery.EventAdded || ev.Server.Name != "weather-mcp" || ev.Server.Transport != config.TransportHTTP {
		t.Fatalf("expected zero-label auto-probed weather-mcp, got %+v", ev)
	}
}

func TestMCPJSONProviderAutoImportsAndSkipsSelf(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	dir := t.TempDir()
	jsonPath := filepath.Join(dir, "mcp.json")

	initial := `{
  "mcpServers": {
    "remote-docs": {
      "url": "http://127.0.0.1:18088/mcp",
      "headers": { "X-Api-Key": "k1" }
    },
    "self-hub": {
      "command": "/usr/local/bin/cell-mcp",
      "args": ["-transport", "stdio"]
    },
    "off-server": {
      "url": "http://127.0.0.1:18089/mcp",
      "disabled": true
    }
  }
}`
	if err := os.WriteFile(jsonPath, []byte(initial), 0o644); err != nil {
		t.Fatalf("write mcp.json: %v", err)
	}

	p := discovery.NewMCPJSONProvider([]string{jsonPath}, quietLogger())
	p.SetDebounceForTest(testDebounce)
	ch, err := p.Start(ctx)
	if err != nil {
		t.Fatalf("MCPJSONProvider.Start: %v", err)
	}

	ev := waitEvent(t, ch, 3*time.Second)
	if ev.Type != discovery.EventAdded || ev.Server.Name != "remote-docs" || ev.Server.URL != "http://127.0.0.1:18088/mcp" {
		t.Fatalf("unexpected imported server: %+v", ev)
	}

	// Ensure self-hub and disabled off-server were skipped.
	select {
	case extra := <-ch:
		t.Fatalf("unexpected extra event (self or disabled should be skipped): %+v", extra)
	case <-time.After(testDebounce + quietWindow):
	}

	// Edit mcp.json to add a second server -> hot-reloads automatically.
	updated := `{
  "mcpServers": {
    "remote-docs": {
      "url": "http://127.0.0.1:18088/mcp",
      "headers": { "X-Api-Key": "k1" }
    },
    "legacy-sse": {
      "serverUrl": "http://127.0.0.1:18090/sse"
    }
  }
}`
	if err := os.WriteFile(jsonPath, []byte(updated), 0o644); err != nil {
		t.Fatalf("update mcp.json: %v", err)
	}
	ev2 := waitEvent(t, ch, 4*time.Second)
	if ev2.Type != discovery.EventAdded || ev2.Server.Name != "legacy-sse" || ev2.Server.Transport != config.TransportSSE {
		t.Fatalf("unexpected hot-reloaded mcp.json event: %+v", ev2)
	}
}

func TestPushProviderRegisterAndTTLExpiry(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	p := discovery.NewPushProvider(quietLogger())
	p.SetReapIntervalForTest(20 * time.Millisecond)
	ch, err := p.Start(ctx)
	if err != nil {
		t.Fatalf("PushProvider.Start: %v", err)
	}

	err = p.Register(config.ServerConfig{
		Name:      "ephemeral-svc",
		Transport: config.TransportHTTP,
		URL:       "http://192.168.1.99:9000/mcp",
	}, 200*time.Millisecond)
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	evAdd := waitEvent(t, ch, 2*time.Second)
	if evAdd.Type != discovery.EventAdded || evAdd.Server.Name != "ephemeral-svc" {
		t.Fatalf("unexpected register event: %+v", evAdd)
	}

	// Wait for automatic TTL eviction.
	evExp := waitEvent(t, ch, 3*time.Second)
	if evExp.Type != discovery.EventRemoved || evExp.Server.Name != "ephemeral-svc" {
		t.Fatalf("expected TTL expiry removal, got %+v", evExp)
	}
}
