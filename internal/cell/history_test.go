package cell

import (
	"sync"
	"testing"
	"time"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
)

func TestMetricsHistoryRingWrapsAndComputesDeltas(t *testing.T) {
	h := newMetricsHistory(time.Second, 3)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	var totals metricTotals
	for i := range 5 {
		totals.calls += uint64(i + 1)
		totals.errors += 1
		totals.hist[2] += uint64(i + 1)
		totals.maxNs = int64(10 * time.Millisecond)
		h.add(HistoryPoint{Timestamp: base.Add(time.Duration(i) * time.Second)}, totals)
	}

	snap := h.snapshot(0, base.Add(10*time.Second))
	if snap.Capacity != 3 || len(snap.Points) != 3 {
		t.Fatalf("capacity=%d points=%d", snap.Capacity, len(snap.Points))
	}
	for i, p := range snap.Points {
		wantTS := base.Add(time.Duration(i+2) * time.Second)
		if !p.Timestamp.Equal(wantTS) {
			t.Fatalf("point %d ts = %v, want %v (oldest first)", i, p.Timestamp, wantTS)
		}
		if p.Calls != uint64(i+3) || p.Errors != 1 {
			t.Fatalf("point %d deltas = %d calls / %d errors", i, p.Calls, p.Errors)
		}
		if p.P95LatencyMs <= 5 || p.P95LatencyMs > 10 {
			t.Fatalf("point %d p95 = %v, want within (5,10]", i, p.P95LatencyMs)
		}
	}
	if last := snap.Points[2]; last.TotalCalls != 15 {
		t.Fatalf("total_calls = %d, want 15", last.TotalCalls)
	}

	recent := h.snapshot(2*time.Second, base.Add(5*time.Second)) // keeps ts 3s and 4s
	if n := len(recent.Points); n != 2 {
		t.Fatalf("window filter kept %d points, want 2", n)
	}
}

func TestMetricsHistoryEmptySnapshotIsNotNil(t *testing.T) {
	snap := newMetricsHistory(0, 0).snapshot(0, time.Now())
	if snap.Points == nil || len(snap.Points) != 0 || snap.Capacity != defaultHistoryCapacity {
		t.Fatalf("unexpected empty snapshot: %+v", snap)
	}
}

func TestSampleHistoryConcurrentWithRecording(t *testing.T) {
	c, err := New(config.Default())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 500 {
			c.metrics.Record("alpha__tool", time.Millisecond, "")
		}
	}()
	go func() {
		defer wg.Done()
		for i := range 50 {
			c.sampleHistory(time.Now().Add(time.Duration(i) * time.Millisecond))
			_ = c.MetricsHistory(0)
		}
	}()
	wg.Wait()
	c.sampleHistory(time.Now().Add(time.Second))

	snap := c.MetricsHistory(0)
	var sum uint64
	for _, p := range snap.Points {
		sum += p.Calls
	}
	// The first sample has no baseline, so its interval count is zero; all later
	// calls must be accounted for exactly once.
	first := snap.Points[0].TotalCalls
	if sum != 500-first {
		t.Fatalf("interval calls sum = %d, want %d", sum, 500-first)
	}
}
