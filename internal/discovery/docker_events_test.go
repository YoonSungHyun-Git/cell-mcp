package discovery_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/discovery"
)

func TestDockerProviderRealTimeEventsStream(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var (
		mu         sync.Mutex
		containers []discovery.DockerContainer
	)
	eventPush := make(chan string, 8)
	streamConnected := make(chan struct{}, 1)

	mockDocker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/containers/json":
			mu.Lock()
			snap := append([]discovery.DockerContainer(nil), containers...)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(snap)

		case "/events":
			w.Header().Set("Content-Type", "application/json")
			flusher, ok := w.(http.Flusher)
			if !ok {
				http.Error(w, "streaming unsupported", http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusOK)
			flusher.Flush()
			select {
			case streamConnected <- struct{}{}:
			default:
			}
			for {
				select {
				case <-r.Context().Done():
					return
				case msg := <-eventPush:
					_, _ = fmt.Fprintln(w, msg)
					flusher.Flush()
				}
			}

		default:
			http.NotFound(w, r)
		}
	}))
	// Cancel the provider (which drops its /events connection) before closing the server:
	// httptest.Server.Close waits for in-flight handlers, and the streaming /events handler
	// only returns once the client disconnects.
	defer func() {
		cancel()
		mockDocker.Close()
	}()

	lister := discovery.NewDockerHTTPLister(mockDocker.URL, mockDocker.Client())
	autoProbe := false
	prov := discovery.NewDockerProvider(config.DockerScanConfig{
		Enabled:      true,
		AutoProbe:    &autoProbe,
		ScanInterval: 10 * time.Minute, // Huge polling interval so ONLY /events can trigger discovery!
	}, lister, nil)

	evCh, err := prov.Start(ctx)
	if err != nil {
		t.Fatalf("prov.Start: %v", err)
	}

	// Wait for /events stream to connect.
	select {
	case <-streamConnected:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for DockerProvider to subscribe to /events")
	}

	// Simulate a new labeled MCP container starting -> push a Docker "start" event.
	mu.Lock()
	containers = []discovery.DockerContainer{
		{
			ID:    "abcdef1234567890",
			Names: []string{"/realtime-mcp"},
			Labels: map[string]string{
				"cell.mcp.enable":    "true",
				"cell.mcp.name":      "realtime-mcp",
				"cell.mcp.transport": "http",
				"cell.mcp.port":      "9090",
			},
			Ports: []discovery.DockerPortMapping{
				{IP: "127.0.0.1", PrivatePort: 9090, PublicPort: 19090, Type: "tcp"},
			},
		},
	}
	mu.Unlock()
	eventPush <- `{"Type":"container","Action":"start","id":"abcdef1234567890"}`

	select {
	case ev := <-evCh:
		if ev.Type != discovery.EventAdded || ev.Server.Name != "realtime-mcp" {
			t.Fatalf("unexpected start event: %+v", ev)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for immediate EventAdded from Docker /events")
	}

	// Simulate the container dying -> push a Docker "die" event.
	mu.Lock()
	containers = nil
	mu.Unlock()
	eventPush <- `{"Type":"container","Action":"die","id":"abcdef1234567890"}`

	select {
	case ev := <-evCh:
		if ev.Type != discovery.EventRemoved || ev.Server.Name != "realtime-mcp" {
			t.Fatalf("unexpected die event: %+v", ev)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for immediate EventRemoved from Docker /events")
	}
}
