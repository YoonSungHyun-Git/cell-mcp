package cell

import (
	"context"
	"fmt"
	"sync"
	"time"
)

const (
	defaultHistoryInterval = 10 * time.Second
	defaultHistoryCapacity = 360 // one hour at the default interval
)

// HistoryPoint is one sample of gateway activity. Calls, Errors and P95LatencyMs cover the
// interval since the previous sample; the remaining fields are point-in-time values.
type HistoryPoint struct {
	Timestamp     time.Time `json:"ts"`
	Calls         uint64    `json:"calls"`
	Errors        uint64    `json:"errors"`
	P95LatencyMs  float64   `json:"p95_latency_ms"`
	TotalCalls    uint64    `json:"total_calls"`
	Servers       int       `json:"servers"`
	Healthy       int       `json:"healthy"`
	Degraded      int       `json:"degraded"`
	Connecting    int       `json:"connecting"`
	Isolated      int       `json:"isolated"`
	Stopped       int       `json:"stopped"`
	UsedBytes     int64     `json:"used_bytes"`
	UsedDiskBytes int64     `json:"used_disk_bytes"`
	ActiveBlobs   int       `json:"active_blobs"`
	TokensSaved   uint64    `json:"tokens_saved"`
	ZeroCopyHops  uint64    `json:"zero_copy_transfers"`
}

// HistorySnapshot is the JSON body of GET /api/v1/metrics/history.
type HistorySnapshot struct {
	IntervalSeconds float64        `json:"interval_seconds"`
	Capacity        int            `json:"capacity"`
	Points          []HistoryPoint `json:"points"`
}

// metricsHistory is a fixed-size ring buffer of HistoryPoints.
type metricsHistory struct {
	mu       sync.RWMutex
	interval time.Duration
	points   []HistoryPoint
	next     int
	full     bool
	prev     metricTotals
	hasPrev  bool
}

func newMetricsHistory(interval time.Duration, capacity int) *metricsHistory {
	if interval <= 0 {
		interval = defaultHistoryInterval
	}
	if capacity <= 0 {
		capacity = defaultHistoryCapacity
	}
	return &metricsHistory{interval: interval, points: make([]HistoryPoint, capacity)}
}

// add derives interval deltas from cumulative totals and appends the point.
func (h *metricsHistory) add(p HistoryPoint, totals metricTotals) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.hasPrev && totals.calls >= h.prev.calls {
		p.Calls = totals.calls - h.prev.calls
		p.Errors = totals.errors - h.prev.errors
		var delta latencyHistogram
		for i := range delta {
			delta[i] = totals.hist[i] - h.prev.hist[i]
		}
		p.P95LatencyMs = QuantileFromBuckets(delta[:], 0.95, nsToMs(totals.maxNs))
	}
	p.TotalCalls = totals.calls
	h.prev, h.hasPrev = totals, true

	h.points[h.next] = p
	h.next = (h.next + 1) % len(h.points)
	if h.next == 0 {
		h.full = true
	}
}

// snapshot returns points oldest-first, limited to those newer than now-window when window > 0.
func (h *metricsHistory) snapshot(window time.Duration, now time.Time) HistorySnapshot {
	h.mu.RLock()
	defer h.mu.RUnlock()
	var ordered []HistoryPoint
	if h.full {
		ordered = append(ordered, h.points[h.next:]...)
	}
	ordered = append(ordered, h.points[:h.next]...)
	if window > 0 {
		cutoff := now.Add(-window)
		i := 0
		for i < len(ordered) && ordered[i].Timestamp.Before(cutoff) {
			i++
		}
		ordered = ordered[i:]
	}
	if ordered == nil {
		ordered = []HistoryPoint{}
	}
	return HistorySnapshot{
		IntervalSeconds: h.interval.Seconds(),
		Capacity:        len(h.points),
		Points:          ordered,
	}
}

// sampleHistory records one HistoryPoint from the Cell's current state.
func (c *Cell) sampleHistory(now time.Time) {
	p := HistoryPoint{Timestamp: now.UTC()}

	c.mu.RLock()
	orgs := make([]*Organelle, 0, len(c.organelles))
	for _, org := range c.organelles {
		orgs = append(orgs, org)
	}
	c.mu.RUnlock()
	for _, org := range orgs {
		p.Servers++
		switch org.Status().State {
		case StateHealthy:
			p.Healthy++
		case StateDegraded:
			p.Degraded++
		case StateConnecting:
			p.Connecting++
		case StateIsolated:
			p.Isolated++
		case StateStopped:
			p.Stopped++
		}
	}

	dp := c.dataPlane.Stats()
	p.UsedBytes = dp.UsedBytes
	p.UsedDiskBytes = dp.UsedDiskBytes
	p.ActiveBlobs = dp.ActiveBlobs
	p.TokensSaved = dp.EstimatedTokensSaved
	p.ZeroCopyHops = dp.TotalZeroCopyTransfers

	c.history.add(p, c.metrics.totals())
	c.watchErrors(now)
}

// watchErrors records an Errors event when a server's failure rate over the last minute
// crosses errorWatchOn, and another when it falls back under errorWatchOff.
func (c *Cell) watchErrors(now time.Time) {
	snap := c.metrics.Snapshot()
	totals := make(map[string][2]uint64, len(snap.Servers))
	lastErr := map[string]string{}
	for _, s := range snap.Servers {
		totals[s.Server] = [2]uint64{s.Calls, s.Errors}
	}
	for _, t := range snap.Tools {
		if t.LastError != "" && t.Server != "" {
			if _, ok := lastErr[t.Server]; !ok {
				lastErr[t.Server] = t.LastError
			}
		}
	}
	for _, ch := range c.errWatch.observe(now, totals) {
		pct := 0.0
		if ch.calls > 0 {
			pct = 100 * float64(ch.errors) / float64(ch.calls)
		}
		if ch.failing {
			text := fmt.Sprintf("%.0f%% of calls failed in the last minute (%d of %d)", pct, ch.errors, ch.calls)
			if e := lastErr[ch.server]; e != "" {
				text += ": " + truncateText(e, 160)
			}
			c.recordEvent(EventKindErrors, ch.server, text)
		} else {
			c.recordEvent(EventKindErrors, ch.server, fmt.Sprintf("error rate back to %.0f%% in the last minute", pct))
		}
	}
}

func truncateText(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

func (c *Cell) runHistorySampler(ctx context.Context) {
	defer c.wg.Done()
	c.sampleHistory(time.Now())
	ticker := time.NewTicker(c.history.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			c.sampleHistory(now)
		}
	}
}

// MetricsHistory returns recorded activity samples, oldest first. window <= 0 returns all.
func (c *Cell) MetricsHistory(window time.Duration) HistorySnapshot {
	return c.history.snapshot(window, time.Now())
}
