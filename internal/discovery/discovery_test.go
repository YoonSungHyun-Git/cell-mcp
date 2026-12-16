package discovery_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/discovery"
)

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
}

// testDebounce replaces the 200-250ms production fsnotify debounce in tests. It stays long
// enough to coalesce the several events one os.WriteFile produces on every platform.
const testDebounce = 50 * time.Millisecond

// quietWindow is how long a test waits, beyond the debounce, to assert that NO event follows.
const quietWindow = 250 * time.Millisecond

func waitEvent(t *testing.T, ch <-chan discovery.Event, timeout time.Duration) discovery.Event {
	t.Helper()
	select {
	case ev, ok := <-ch:
		if !ok {
			t.Fatal("discovery event channel closed unexpectedly")
		}
		return ev
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for discovery event after %s", timeout)
		return discovery.Event{}
	}
}

func TestSanitizeServerNameAndParsePortSpecs(t *testing.T) {
	if got := discovery.SanitizeServerName("/my__mcp server!"); got != "my-mcp-server-" {
		t.Fatalf("SanitizeServerName = %q", got)
	}
	if got := discovery.SanitizeServerName("___"); got != "plugin" {
		t.Fatalf("SanitizeServerName(___) = %q, want plugin", got)
	}

	ports, err := discovery.ParsePortSpecs([]string{"8081-8083", "18081", "8082"})
	if err != nil {
		t.Fatalf("ParsePortSpecs: %v", err)
	}
	if len(ports) != 4 || ports[0] != 8081 || ports[1] != 8082 || ports[2] != 8083 || ports[3] != 18081 {
		t.Fatalf("unexpected ports: %v", ports)
	}
	if _, err := discovery.ParsePortSpecs([]string{"9000-8000"}); err == nil {
		t.Fatal("expected error for reversed port range")
	}
}

func TestFileWatchProviderHotReload(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "cell.yaml")

	initial := `
servers:
  - name: alpha
    transport: http
    url: http://127.0.0.1:9001/mcp
  - name: beta
    transport: http
    url: http://127.0.0.1:9002/mcp
`
	if err := os.WriteFile(cfgPath, []byte(initial), 0o644); err != nil {
		t.Fatalf("write initial config: %v", err)
	}

	p := discovery.NewFileWatchProvider(cfgPath, quietLogger())
	p.SetDebounceForTest(testDebounce)
	ch, err := p.Start(ctx)
	if err != nil {
		t.Fatalf("FileWatchProvider.Start: %v", err)
	}

	ev1 := waitEvent(t, ch, 3*time.Second)
	ev2 := waitEvent(t, ch, 3*time.Second)
	if ev1.Type != discovery.EventAdded || ev1.Server.Name != "alpha" ||
		ev2.Type != discovery.EventAdded || ev2.Server.Name != "beta" {
		t.Fatalf("unexpected initial events: %+v, %+v", ev1, ev2)
	}

	// Write invalid YAML first -> should be safely ignored without emitting removals.
	if err := os.WriteFile(cfgPath, []byte("servers: [invalid: yaml: {{"), 0o644); err != nil {
		t.Fatalf("write invalid yaml: %v", err)
	}
	select {
	case ev := <-ch:
		t.Fatalf("expected invalid YAML to emit no events, got %+v", ev)
	case <-time.After(testDebounce + quietWindow):
	}

	// Now update config: keep alpha unchanged, remove beta, add gamma, and update? Let's update alpha URL + remove beta + add gamma.
	updated := `
servers:
  - name: alpha
    transport: http
    url: http://127.0.0.1:9101/mcp
  - name: gamma
    transport: sse
    url: http://127.0.0.1:9003/sse
`
	if err := os.WriteFile(cfgPath, []byte(updated), 0o644); err != nil {
		t.Fatalf("write updated config: %v", err)
	}

	got := map[string]discovery.EventType{}
	for i := 0; i < 3; i++ {
		ev := waitEvent(t, ch, 4*time.Second)
		got[ev.Server.Name] = ev.Type
	}
	if got["beta"] != discovery.EventRemoved || got["alpha"] != discovery.EventUpdated || got["gamma"] != discovery.EventAdded {
		t.Fatalf("unexpected hot-reload diff events: %+v", got)
	}
}

func TestPluginDirProviderManifestAndBinary(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	pluginDir := t.TempDir()
	p := discovery.NewPluginDirProvider([]string{pluginDir}, quietLogger())
	p.SetDebounceForTest(testDebounce)
	ch, err := p.Start(ctx)
	if err != nil {
		t.Fatalf("PluginDirProvider.Start: %v", err)
	}

	// 1. Drop a YAML plugin manifest (name inferred from filename).
	manifestPath := filepath.Join(pluginDir, "weather.yaml")
	manifest1 := `
transport: http
url: http://127.0.0.1:19100/mcp
`
	if err := os.WriteFile(manifestPath, []byte(manifest1), 0o644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	evAdd := waitEvent(t, ch, 4*time.Second)
	if evAdd.Type != discovery.EventAdded || evAdd.Server.Name != "weather" || evAdd.Server.URL != "http://127.0.0.1:19100/mcp" {
		t.Fatalf("unexpected manifest add event: %+v", evAdd)
	}

	// 2. Drop a bare executable plugin binary.
	binName := "calc-mcp"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	binPath := filepath.Join(pluginDir, binName)
	if err := os.WriteFile(binPath, []byte("fake-binary"), 0o755); err != nil {
		t.Fatalf("write binary: %v", err)
	}
	evBin := waitEvent(t, ch, 4*time.Second)
	if evBin.Type != discovery.EventAdded || evBin.Server.Name != "calc-mcp" || evBin.Server.Transport != config.TransportStdio {
		t.Fatalf("unexpected binary add event: %+v", evBin)
	}

	// 3. Modify the manifest -> EventUpdated.
	manifest2 := `
transport: http
url: http://127.0.0.1:19101/mcp
`
	if err := os.WriteFile(manifestPath, []byte(manifest2), 0o644); err != nil {
		t.Fatalf("update manifest: %v", err)
	}
	evUpd := waitEvent(t, ch, 4*time.Second)
	if evUpd.Type != discovery.EventUpdated || evUpd.Server.Name != "weather" || evUpd.Server.URL != "http://127.0.0.1:19101/mcp" {
		t.Fatalf("unexpected manifest update event: %+v", evUpd)
	}

	// 4. Delete the manifest -> EventRemoved.
	if err := os.Remove(manifestPath); err != nil {
		t.Fatalf("remove manifest: %v", err)
	}
	evRem := waitEvent(t, ch, 4*time.Second)
	if evRem.Type != discovery.EventRemoved || evRem.Server.Name != "weather" {
		t.Fatalf("unexpected manifest remove event: %+v", evRem)
	}
}

func TestDockerProviderLabelDiscovery(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var (
		mu         sync.Mutex
		containers = []discovery.DockerContainer{
			{
				ID:    "111111111111",
				Names: []string{"/mcp-github"},
				Labels: map[string]string{
					"cell.mcp.enable":     "true",
					"cell.mcp.name":       "github",
					"cell.mcp.transport":  "http",
					"cell.mcp.port":       "8080",
					"cell.mcp.path":       "/mcp",
					"cell.mcp.auth_token": "tok-abc",
				},
				Ports: []discovery.DockerPortMapping{
					{IP: "0.0.0.0", PrivatePort: 8080, PublicPort: 18080, Type: "tcp"},
				},
			},
			{
				ID:     "222222222222",
				Names:  []string{"/redis"},
				Labels: map[string]string{"app": "redis"}, // Not enabled for MCP
			},
		}
	)

	dockerAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/containers/json" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		snapshot := append([]discovery.DockerContainer(nil), containers...)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(snapshot)
	}))
	defer dockerAPI.Close()

	lister := discovery.NewDockerHTTPLister(dockerAPI.URL, dockerAPI.Client())
	p := discovery.NewDockerProvider(config.DockerScanConfig{
		Enabled:      true,
		LabelPrefix:  "cell.mcp",
		DefaultHost:  "127.0.0.1",
		ScanInterval: 100 * time.Millisecond,
	}, lister, quietLogger())

	ch, err := p.Start(ctx)
	if err != nil {
		t.Fatalf("DockerProvider.Start: %v", err)
	}

	evAdd := waitEvent(t, ch, 3*time.Second)
	if evAdd.Type != discovery.EventAdded ||
		evAdd.Server.Name != "github" ||
		evAdd.Server.URL != "http://127.0.0.1:18080/mcp" ||
		evAdd.Server.Headers["Authorization"] != "Bearer tok-abc" {
		t.Fatalf("unexpected docker add event: %+v", evAdd)
	}

	// Simulate container stopping.
	mu.Lock()
	containers = nil
	mu.Unlock()

	evRem := waitEvent(t, ch, 3*time.Second)
	if evRem.Type != discovery.EventRemoved || evRem.Server.Name != "github" {
		t.Fatalf("unexpected docker remove event: %+v", evRem)
	}
}

func TestPortScanProviderDetectsMCPAndPeerCells(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// 1. Spin up a plain Streamable HTTP MCP server on an ephemeral port.
	mcpSrv := mcp.NewServer(&mcp.Implementation{Name: "local-mcp", Version: "0.1"}, nil)
	mux1 := http.NewServeMux()
	mux1.Handle("/mcp", mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return mcpSrv }, nil))
	srv1 := httptest.NewServer(mux1)
	defer srv1.Close()

	// 2. Spin up a Peer Cell endpoint (/healthz + /mcp) on another ephemeral port.
	peerMCP := mcp.NewServer(&mcp.Implementation{Name: "peer-cell", Version: "0.1"}, nil)
	mux2 := http.NewServeMux()
	mux2.Handle("/mcp", mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return peerMCP }, nil))
	mux2.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok", "cell_id": "cell-peer-99"})
	})
	srv2 := httptest.NewServer(mux2)
	defer srv2.Close()

	_, port1Str, _ := net.SplitHostPort(srv1.Listener.Addr().String())
	_, port2Str, _ := net.SplitHostPort(srv2.Listener.Addr().String())
	port1, _ := strconv.Atoi(port1Str)
	port2, _ := strconv.Atoi(port2Str)

	p := discovery.NewPortScanProvider(config.PortScanConfig{
		Enabled:      true,
		Host:         "127.0.0.1",
		Ports:        []string{strconv.Itoa(port1), strconv.Itoa(port2)},
		Paths:        []string{"/mcp", "/sse"},
		ScanInterval: 150 * time.Millisecond,
		ProbeTimeout: 1 * time.Second,
	}, "cell-self-01", "", quietLogger())
	p.SetMinFastIntervalForTest(50 * time.Millisecond)

	ch, err := p.Start(ctx)
	if err != nil {
		t.Fatalf("PortScanProvider.Start: %v", err)
	}

	discovered := map[string]config.ServerConfig{}
	for i := 0; i < 2; i++ {
		ev := waitEvent(t, ch, 4*time.Second)
		if ev.Type != discovery.EventAdded {
			t.Fatalf("expected EventAdded, got %+v", ev)
		}
		discovered[ev.Server.Name] = ev.Server
	}

	peerSrv, ok := discovered["cell-peer-99"]
	if !ok || !peerSrv.IsPeer || peerSrv.Transport != config.TransportHTTP {
		t.Fatalf("expected peer cell-peer-99 with IsPeer=true, got %+v", discovered)
	}
	// Streamable HTTP probe now extracts the real MCP serverInfo.name ("local-mcp") automatically!
	plainSrv, ok := discovered["local-mcp"]
	if !ok || plainSrv.IsPeer || plainSrv.Transport != config.TransportHTTP {
		t.Fatalf("expected plain MCP local-mcp (from serverInfo.name), got %+v", discovered)
	}

	// Shut down srv1 -> PortScanProvider should emit EventRemoved.
	srv1.Close()
	evRem := waitEvent(t, ch, 4*time.Second)
	if evRem.Type != discovery.EventRemoved || evRem.Server.Name != "local-mcp" {
		t.Fatalf("expected removal of local-mcp, got %+v", evRem)
	}
}
