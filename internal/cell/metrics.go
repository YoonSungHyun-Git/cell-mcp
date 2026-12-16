package cell

import (
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/protocol"
)

// LatencyBucketBoundsMs are the inclusive upper bounds (in milliseconds) of the fixed latency
// histogram buckets. A final overflow bucket counts everything slower than the last bound.
var LatencyBucketBoundsMs = []float64{1, 5, 10, 25, 50, 100, 250, 500, 1000, 2500, 5000, 10000}

const latencyBucketCount = 13 // len(LatencyBucketBoundsMs) + 1 overflow bucket

type latencyHistogram [latencyBucketCount]uint64

func (h *latencyHistogram) observe(durNs int64) {
	ms := float64(durNs) / float64(time.Millisecond)
	for i, bound := range LatencyBucketBoundsMs {
		if ms <= bound {
			h[i]++
			return
		}
	}
	h[latencyBucketCount-1]++
}

func (h *latencyHistogram) slice() []uint64 {
	out := make([]uint64, latencyBucketCount)
	copy(out, h[:])
	return out
}

// QuantileFromBuckets estimates the q-quantile (0 < q <= 1) of a latency histogram laid out
// like LatencyBucketBoundsMs plus an overflow bucket, interpolating linearly inside the bucket.
// maxMs caps the estimate and is used for the open-ended overflow bucket.
func QuantileFromBuckets(buckets []uint64, q float64, maxMs float64) float64 {
	var total uint64
	for _, c := range buckets {
		total += c
	}
	if total == 0 {
		return 0
	}
	rank := q * float64(total)
	var cum float64
	for i, c := range buckets {
		if c == 0 {
			continue
		}
		next := cum + float64(c)
		if next >= rank {
			lower := 0.0
			if i > 0 {
				lower = LatencyBucketBoundsMs[i-1]
			}
			if i >= len(LatencyBucketBoundsMs) {
				return round2(max(maxMs, lower))
			}
			upper := LatencyBucketBoundsMs[i]
			v := lower + (upper-lower)*((rank-cum)/float64(c))
			if maxMs > 0 && v > maxMs {
				v = maxMs
			}
			return round2(v)
		}
		cum = next
	}
	return round2(maxMs)
}

func round2(v float64) float64 { return float64(int64(v*100+0.5)) / 100.0 }

// ToolMetricSnapshot summarizes call volume, errors, and latency for a single qualified tool.
type ToolMetricSnapshot struct {
	Tool           string     `json:"tool"`
	Server         string     `json:"server"`
	Calls          uint64     `json:"calls"`
	Errors         uint64     `json:"errors"`
	AvgLatencyMs   float64    `json:"avg_latency_ms"`
	MaxLatencyMs   int64      `json:"max_latency_ms"`
	P50LatencyMs   float64    `json:"p50_latency_ms"`
	P95LatencyMs   float64    `json:"p95_latency_ms"`
	P99LatencyMs   float64    `json:"p99_latency_ms"`
	LatencyBuckets []uint64   `json:"latency_buckets"`
	LastError      string     `json:"last_error,omitempty"`
	LastErrorAt    *time.Time `json:"last_error_at,omitempty"`
	LastCalledAt   time.Time  `json:"last_called_at"`
}

// ServerMetricSnapshot aggregates tool metrics by downstream server namespace.
type ServerMetricSnapshot struct {
	Server       string  `json:"server"`
	Tools        int     `json:"tools"`
	Calls        uint64  `json:"calls"`
	Errors       uint64  `json:"errors"`
	AvgLatencyMs float64 `json:"avg_latency_ms"`
	P95LatencyMs float64 `json:"p95_latency_ms"`
}

// MetricsSnapshot summarizes gateway-wide and per-tool invocation metrics.
type MetricsSnapshot struct {
	TotalCalls            uint64                 `json:"total_calls"`
	TotalErrors           uint64                 `json:"total_errors"`
	P50LatencyMs          float64                `json:"p50_latency_ms"`
	P95LatencyMs          float64                `json:"p95_latency_ms"`
	P99LatencyMs          float64                `json:"p99_latency_ms"`
	LatencyBucketBoundsMs []float64              `json:"latency_bucket_bounds_ms"`
	LatencyBuckets        []uint64               `json:"latency_buckets"`
	Servers               []ServerMetricSnapshot `json:"servers,omitempty"`
	Tools                 []ToolMetricSnapshot   `json:"tools,omitempty"`
}

type toolMetricEntry struct {
	calls          uint64
	errors         uint64
	totalLatencyNs int64
	maxLatencyNs   int64
	hist           latencyHistogram
	lastError      string
	lastErrorAt    time.Time
	lastCalledAt   time.Time
}

const (
	defaultMaxTrackedTools = 1000
	maxSnapshotTools       = 100
	unknownToolMetricKey   = "__unknown__"
	overflowToolMetricKey  = "__other__"
	// gatewayServerKey groups tools that are not namespaced to a downstream server
	// (built-in gateway tools). Server names cannot contain "__", so it never collides.
	gatewayServerKey = "__gateway__"
)

type toolMetrics struct {
	mu          sync.RWMutex
	maxEntries  int
	totalCalls  uint64
	totalErrors uint64
	maxNs       int64
	hist        latencyHistogram
	byTool      map[string]*toolMetricEntry
	// recent keeps the newest failed calls, oldest first, with more of the message than
	// last_error so the dashboard can show and parse the whole error.
	recent []ErrorRecord
}

const (
	maxRecentErrors     = 200
	maxErrorDetailBytes = 8 << 10
	maxLastErrorBytes   = 300
)

// ErrorRecord is one failed tool call, kept for GET /api/v1/errors.
type ErrorRecord struct {
	TS        time.Time `json:"ts"`
	Tool      string    `json:"tool"`
	Server    string    `json:"server"`
	Message   string    `json:"message"`
	LatencyMs float64   `json:"latency_ms"`
	Truncated bool      `json:"truncated,omitempty"`
}

// ErrorsSnapshot is the payload of GET /api/v1/errors.
type ErrorsSnapshot struct {
	Capacity int           `json:"capacity"`
	Errors   []ErrorRecord `json:"errors"` // newest first
}

// clipUTF8 shortens s to at most n bytes without splitting a UTF-8 character.
func clipUTF8(s string, n int) (string, bool) {
	if len(s) <= n {
		return s, false
	}
	return strings.ToValidUTF8(s[:n], ""), true
}

// metricTotals is a cheap cumulative view used by the history sampler.
type metricTotals struct {
	calls  uint64
	errors uint64
	hist   latencyHistogram
	maxNs  int64
}

func newToolMetrics() *toolMetrics {
	return newToolMetricsWithCap(defaultMaxTrackedTools)
}

func newToolMetricsWithCap(maxEntries int) *toolMetrics {
	if maxEntries <= 0 {
		maxEntries = defaultMaxTrackedTools
	}
	return &toolMetrics{
		maxEntries: maxEntries,
		byTool:     make(map[string]*toolMetricEntry),
	}
}

// Record logs a completed tool invocation (errMsg == "" means success).
func (m *toolMetrics) Record(toolName string, dur time.Duration, errMsg string) {
	if m == nil || toolName == "" {
		return
	}
	now := time.Now()
	durNs := dur.Nanoseconds()
	if durNs < 0 {
		durNs = 0
	}
	calledName := toolName

	m.mu.Lock()
	defer m.mu.Unlock()

	m.totalCalls++
	m.hist.observe(durNs)
	if durNs > m.maxNs {
		m.maxNs = durNs
	}
	e, ok := m.byTool[toolName]
	if !ok {
		if len(m.byTool) >= m.maxEntries && !m.evictOldestLocked() {
			toolName = overflowToolMetricKey
			e, ok = m.byTool[toolName]
		}
		if !ok {
			e = &toolMetricEntry{}
			m.byTool[toolName] = e
		}
	}
	e.calls++
	e.totalLatencyNs += durNs
	if durNs > e.maxLatencyNs {
		e.maxLatencyNs = durNs
	}
	e.hist.observe(durNs)
	e.lastCalledAt = now

	if errMsg != "" {
		m.totalErrors++
		e.errors++
		detail, cut := clipUTF8(errMsg, maxErrorDetailBytes)
		m.recent = append(m.recent, ErrorRecord{
			TS: now, Tool: calledName, Server: metricServerName(calledName), Message: detail,
			LatencyMs: round2(float64(durNs) / float64(time.Millisecond)), Truncated: cut,
		})
		if len(m.recent) > maxRecentErrors {
			m.recent = slices.Delete(m.recent, 0, len(m.recent)-maxRecentErrors)
		}
		if short, cut := clipUTF8(errMsg, maxLastErrorBytes); cut {
			errMsg = short + "..."
		}
		e.lastError = errMsg
		e.lastErrorAt = now
	}
}

// RecentErrors returns kept failed calls, newest first, optionally only those of one
// server or one tool, at most limit (0 = all kept).
func (m *toolMetrics) RecentErrors(server, tool string, limit int) ErrorsSnapshot {
	out := ErrorsSnapshot{Capacity: maxRecentErrors, Errors: []ErrorRecord{}}
	if m == nil {
		return out
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for i := len(m.recent) - 1; i >= 0; i-- {
		r := m.recent[i]
		if (server != "" && r.Server != server) || (tool != "" && r.Tool != tool) {
			continue
		}
		out.Errors = append(out.Errors, r)
		if limit > 0 && len(out.Errors) >= limit {
			break
		}
	}
	return out
}

// evictOldestLocked drops the tool entry that was called least recently, so a new tool
// can be tracked at the limit. The overflow and unknown-tool buckets are never evicted.
// It reports whether an entry was removed.
func (m *toolMetrics) evictOldestLocked() bool {
	var oldestName string
	var oldest time.Time
	for name, e := range m.byTool {
		if name == overflowToolMetricKey || name == unknownToolMetricKey {
			continue
		}
		if oldestName == "" || e.lastCalledAt.Before(oldest) {
			oldestName, oldest = name, e.lastCalledAt
		}
	}
	if oldestName == "" {
		return false
	}
	delete(m.byTool, oldestName)
	return true
}

// RemoveServer drops the per-tool entries of a detached server. Gateway-wide totals
// keep counting its past calls.
func (m *toolMetrics) RemoveServer(server string) {
	if m == nil || server == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for name := range m.byTool {
		if name == overflowToolMetricKey || name == unknownToolMetricKey {
			continue
		}
		if metricServerName(name) == server {
			delete(m.byTool, name)
		}
	}
	m.recent = slices.DeleteFunc(m.recent, func(r ErrorRecord) bool { return r.Server == server })
}

func (m *toolMetrics) totals() metricTotals {
	if m == nil {
		return metricTotals{}
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return metricTotals{calls: m.totalCalls, errors: m.totalErrors, hist: m.hist, maxNs: m.maxNs}
}

// metricServerName maps a metric key to the server namespace it belongs to.
func metricServerName(tool string) string {
	if tool == unknownToolMetricKey || tool == overflowToolMetricKey {
		return tool
	}
	if server, _, ok := protocol.SplitTool(tool); ok && server != "" {
		return server
	}
	return gatewayServerKey
}

func nsToMs(ns int64) float64 { return float64(ns) / float64(time.Millisecond) }

// Snapshot returns a sorted, point-in-time copy of all tool metrics.
func (m *toolMetrics) Snapshot() MetricsSnapshot {
	if m == nil {
		return MetricsSnapshot{}
	}
	m.mu.RLock()
	defer m.mu.RUnlock()

	type serverAgg struct {
		tools          int
		calls, errors  uint64
		totalLatencyNs int64
		maxNs          int64
		hist           latencyHistogram
	}
	servers := make(map[string]*serverAgg)

	tools := make([]ToolMetricSnapshot, 0, len(m.byTool))
	for name, e := range m.byTool {
		server := metricServerName(name)
		agg := servers[server]
		if agg == nil {
			agg = &serverAgg{}
			servers[server] = agg
		}
		agg.tools++
		agg.calls += e.calls
		agg.errors += e.errors
		agg.totalLatencyNs += e.totalLatencyNs
		agg.maxNs = max(agg.maxNs, e.maxLatencyNs)
		for i := range e.hist {
			agg.hist[i] += e.hist[i]
		}

		avgMs := 0.0
		if e.calls > 0 {
			avgMs = round2(nsToMs(e.totalLatencyNs) / float64(e.calls))
		}
		maxMs := nsToMs(e.maxLatencyNs)
		buckets := e.hist.slice()
		snap := ToolMetricSnapshot{
			Tool:           name,
			Server:         server,
			Calls:          e.calls,
			Errors:         e.errors,
			AvgLatencyMs:   avgMs,
			MaxLatencyMs:   e.maxLatencyNs / int64(time.Millisecond),
			P50LatencyMs:   QuantileFromBuckets(buckets, 0.50, maxMs),
			P95LatencyMs:   QuantileFromBuckets(buckets, 0.95, maxMs),
			P99LatencyMs:   QuantileFromBuckets(buckets, 0.99, maxMs),
			LatencyBuckets: buckets,
			LastError:      e.lastError,
			LastCalledAt:   e.lastCalledAt,
		}
		if !e.lastErrorAt.IsZero() {
			t := e.lastErrorAt
			snap.LastErrorAt = &t
		}
		tools = append(tools, snap)
	}

	slices.SortFunc(tools, func(a, b ToolMetricSnapshot) int {
		if a.Calls != b.Calls {
			if a.Calls > b.Calls {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Tool, b.Tool)
	})
	if len(tools) > maxSnapshotTools {
		tools = tools[:maxSnapshotTools]
	}

	serverSnaps := make([]ServerMetricSnapshot, 0, len(servers))
	for name, agg := range servers {
		s := ServerMetricSnapshot{Server: name, Tools: agg.tools, Calls: agg.calls, Errors: agg.errors}
		if agg.calls > 0 {
			s.AvgLatencyMs = round2(nsToMs(agg.totalLatencyNs) / float64(agg.calls))
		}
		s.P95LatencyMs = QuantileFromBuckets(agg.hist[:], 0.95, nsToMs(agg.maxNs))
		serverSnaps = append(serverSnaps, s)
	}
	slices.SortFunc(serverSnaps, func(a, b ServerMetricSnapshot) int {
		if a.Calls != b.Calls {
			if a.Calls > b.Calls {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Server, b.Server)
	})

	globalBuckets := m.hist.slice()
	globalMax := nsToMs(m.maxNs)
	return MetricsSnapshot{
		TotalCalls:            m.totalCalls,
		TotalErrors:           m.totalErrors,
		P50LatencyMs:          QuantileFromBuckets(globalBuckets, 0.50, globalMax),
		P95LatencyMs:          QuantileFromBuckets(globalBuckets, 0.95, globalMax),
		P99LatencyMs:          QuantileFromBuckets(globalBuckets, 0.99, globalMax),
		LatencyBucketBoundsMs: slices.Clone(LatencyBucketBoundsMs),
		LatencyBuckets:        globalBuckets,
		Servers:               serverSnaps,
		Tools:                 tools,
	}
}
