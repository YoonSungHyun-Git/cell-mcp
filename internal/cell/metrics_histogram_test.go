package cell

import (
	"testing"
	"time"
)

func TestLatencyHistogramBucketBoundaries(t *testing.T) {
	var h latencyHistogram
	for _, d := range []time.Duration{
		0,                       // bucket 0 (<=1ms)
		time.Millisecond,        // bucket 0 (inclusive bound)
		1500 * time.Microsecond, // bucket 1 (<=5ms)
		10 * time.Millisecond,   // bucket 2 (<=10ms)
		10*time.Second + 1,      // overflow
		time.Minute,             // overflow
	} {
		h.observe(d.Nanoseconds())
	}
	want := [latencyBucketCount]uint64{0: 2, 1: 1, 2: 1, latencyBucketCount - 1: 2}
	if h != want {
		t.Fatalf("buckets = %v, want %v", h, want)
	}
}

func TestQuantileFromBuckets(t *testing.T) {
	buckets := make([]uint64, latencyBucketCount)
	if got := QuantileFromBuckets(buckets, 0.95, 0); got != 0 {
		t.Fatalf("empty histogram quantile = %v, want 0", got)
	}

	// 100 observations in (10ms, 25ms]: the median interpolates to the bucket midpoint.
	buckets[3] = 100
	if got := QuantileFromBuckets(buckets, 0.5, 25); got != 17.5 {
		t.Fatalf("p50 = %v, want 17.5", got)
	}
	// The estimate never exceeds the observed maximum.
	if got := QuantileFromBuckets(buckets, 0.99, 12); got != 12 {
		t.Fatalf("p99 capped = %v, want 12", got)
	}

	// Overflow bucket reports the observed maximum.
	over := make([]uint64, latencyBucketCount)
	over[latencyBucketCount-1] = 3
	if got := QuantileFromBuckets(over, 0.5, 42000); got != 42000 {
		t.Fatalf("overflow p50 = %v, want 42000", got)
	}
}

func TestSnapshotPercentilesAndServerAggregation(t *testing.T) {
	m := newToolMetrics()
	for range 90 {
		m.Record("alpha__search", 2*time.Millisecond, "")
	}
	for range 10 {
		m.Record("alpha__search", 400*time.Millisecond, "")
	}
	m.Record("alpha__fetch", 3*time.Millisecond, "boom")
	m.Record("beta__ping", time.Millisecond, "")
	m.Record("cell_search_tools", time.Millisecond, "")
	m.Record(unknownToolMetricKey, 0, "unknown tool")

	s := m.Snapshot()
	if s.TotalCalls != 104 || s.TotalErrors != 2 {
		t.Fatalf("totals = %d/%d", s.TotalCalls, s.TotalErrors)
	}
	if len(s.LatencyBuckets) != latencyBucketCount || len(s.LatencyBucketBoundsMs) != latencyBucketCount-1 {
		t.Fatalf("histogram shape: %d buckets, %d bounds", len(s.LatencyBuckets), len(s.LatencyBucketBoundsMs))
	}
	if s.P50LatencyMs > 5 || s.P99LatencyMs < 250 {
		t.Fatalf("global percentiles p50=%v p99=%v", s.P50LatencyMs, s.P99LatencyMs)
	}

	var search ToolMetricSnapshot
	for _, tm := range s.Tools {
		if tm.Tool == "alpha__search" {
			search = tm
		}
	}
	if search.Server != "alpha" || search.P50LatencyMs > 5 || search.P95LatencyMs <= 250 || search.P95LatencyMs > 400 {
		t.Fatalf("alpha__search snapshot = %+v", search)
	}

	byServer := map[string]ServerMetricSnapshot{}
	for _, sv := range s.Servers {
		byServer[sv.Server] = sv
	}
	if a := byServer["alpha"]; a.Tools != 2 || a.Calls != 101 || a.Errors != 1 {
		t.Fatalf("alpha aggregate = %+v", a)
	}
	if b := byServer["beta"]; b.Calls != 1 {
		t.Fatalf("beta aggregate = %+v", b)
	}
	if g := byServer[gatewayServerKey]; g.Calls != 1 {
		t.Fatalf("gateway aggregate = %+v", g)
	}
	if u := byServer[unknownToolMetricKey]; u.Errors != 1 {
		t.Fatalf("unknown aggregate = %+v", u)
	}
	if s.Servers[0].Server != "alpha" {
		t.Fatalf("servers not sorted by calls: %+v", s.Servers)
	}
}

func TestServerAggregationCountsToolsBeyondSnapshotLimit(t *testing.T) {
	m := newToolMetrics()
	for i := range maxSnapshotTools + 20 {
		m.Record("wide__tool"+string(rune('a'+i%26))+string(rune('a'+i/26)), time.Millisecond, "")
	}
	s := m.Snapshot()
	if len(s.Tools) != maxSnapshotTools {
		t.Fatalf("tools truncated to %d, want %d", len(s.Tools), maxSnapshotTools)
	}
	if len(s.Servers) != 1 || s.Servers[0].Calls != uint64(maxSnapshotTools+20) {
		t.Fatalf("server aggregate must include all tools: %+v", s.Servers)
	}
}
