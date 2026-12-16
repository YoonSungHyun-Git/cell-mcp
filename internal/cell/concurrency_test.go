package cell

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
)

func TestToolMetricsEvictsLeastRecentlyCalledAtLimit(t *testing.T) {
	m := newToolMetricsWithCap(3)
	m.Record("a__x", time.Millisecond, "")
	time.Sleep(2 * time.Millisecond)
	m.Record("a__y", time.Millisecond, "")
	time.Sleep(2 * time.Millisecond)
	m.Record("b__z", time.Millisecond, "")
	time.Sleep(2 * time.Millisecond)
	m.Record("a__y", time.Millisecond, "") // a__x is now the least recently called
	m.Record("c__w", time.Millisecond, "")

	names := map[string]bool{}
	for _, tm := range m.Snapshot().Tools {
		names[tm.Tool] = true
	}
	if names["a__x"] || !names["a__y"] || !names["b__z"] || !names["c__w"] || names[overflowToolMetricKey] {
		t.Fatalf("after eviction: %v", names)
	}
	if got := m.totals().calls; got != 5 {
		t.Fatalf("gateway totals must keep every call, got %d", got)
	}
}

func TestToolMetricsRemoveServer(t *testing.T) {
	m := newToolMetrics()
	m.Record("gone__one", time.Millisecond, "")
	m.Record("gone__two", time.Millisecond, "boom")
	m.Record("kept__one", time.Millisecond, "")
	m.Record(unknownToolMetricKey, time.Millisecond, "unknown")

	m.RemoveServer("gone")
	for _, tm := range m.Snapshot().Tools {
		if metricServerName(tm.Tool) == "gone" {
			t.Fatalf("metrics for detached server remain: %s", tm.Tool)
		}
	}
	if len(m.Snapshot().Tools) != 2 {
		t.Fatalf("other entries must stay: %+v", m.Snapshot().Tools)
	}
}

// inMemoryFactory connects each organelle to a fresh in-process MCP server and counts
// the server sessions that are still open, i.e. organelles still running.
func inMemoryFactory(open *atomic.Int32) TransportFactory {
	return func(cfg config.ServerConfig, _ string, _ *slog.Logger) (mcp.Transport, error) {
		srv := mcp.NewServer(&mcp.Implementation{Name: cfg.Name, Version: "1"}, nil)
		srv.AddTool(&mcp.Tool{Name: "ping", InputSchema: map[string]any{"type": "object"}},
			func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return &mcp.CallToolResult{}, nil
			})
		serverT, clientT := mcp.NewInMemoryTransports()
		ss, err := srv.Connect(context.Background(), serverT, nil)
		if err != nil {
			return nil, err
		}
		open.Add(1)
		go func() {
			_ = ss.Wait()
			open.Add(-1)
		}()
		return clientT, nil
	}
}

// Attaching one name from many goroutines at once must leave exactly one running
// organelle: none may be orphaned outside c.organelles.
func TestConcurrentAttachSameNameLeavesOneOrganelle(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var open atomic.Int32
	cfg := config.Default()
	c, err := New(cfg, WithLogger(slog.New(slog.DiscardHandler)), WithTransportFactory(inMemoryFactory(&open)))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer c.Shutdown()

	for round := 0; round < 5; round++ {
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				// Different args make every attach a config change, so each one replaces the last.
				srv := config.ServerConfig{Name: "dup", Transport: config.TransportStdio, Command: "noop",
					Args: []string{fmt.Sprintf("r%d-%d", round, i)}}
				_ = c.attachServerWithSource(srv, "docker")
			}(i)
		}
		wg.Wait()
	}

	// attachServerWithSource returns before the new organelle's supervisor has connected,
	// and a replaced organelle's in-memory server session finishes closing only after Stop
	// returns. So the open count can pass through 1 (the old session still closing, the new
	// one not yet connected), then drop to 0, before it settles. Wait until the organelle in
	// the map is healthy first: its transport is counted by then, so a session still closing
	// keeps the count above 1, and a count of exactly 1 is final.
	var (
		got     int32
		n       int
		healthy bool
	)
	deadline := time.Now().Add(5 * time.Second)
	for {
		c.mu.RLock()
		n = len(c.organelles)
		org := c.organelles["dup"]
		c.mu.RUnlock()
		healthy = org != nil && org.Status().State == StateHealthy
		got = open.Load()
		if (healthy && got == 1) || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !healthy {
		t.Fatalf("organelle %q did not become healthy", "dup")
	}
	if got != 1 {
		t.Fatalf("running organelles for one name = %d, want 1", got)
	}
	if n != 1 {
		t.Fatalf("organelles in map = %d, want 1", n)
	}
}
