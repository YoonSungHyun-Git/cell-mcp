package cell

import (
	"slices"
	"strings"
	"sync"
	"time"
)

// ToolMetricSnapshot summarizes call volume, errors, and latency for a single qualified tool.
type ToolMetricSnapshot struct {
	Tool         string     `json:"tool"`
	Calls        uint64     `json:"calls"`
	Errors       uint64     `json:"errors"`
	AvgLatencyMs float64    `json:"avg_latency_ms"`
	MaxLatencyMs int64      `json:"max_latency_ms"`
	LastError    string     `json:"last_error,omitempty"`
	LastErrorAt  *time.Time `json:"last_error_at,omitempty"`
	LastCalledAt time.Time  `json:"last_called_at"`
}

// MetricsSnapshot summarizes gateway-wide and per-tool invocation metrics.
type MetricsSnapshot struct {
	TotalCalls  uint64               `json:"total_calls"`
	TotalErrors uint64               `json:"total_errors"`
	Tools       []ToolMetricSnapshot `json:"tools,omitempty"`
}

type toolMetricEntry struct {
	calls          uint64
	errors         uint64
	totalLatencyNs int64
	maxLatencyNs   int64
	lastError      string
	lastErrorAt    time.Time
	lastCalledAt   time.Time
}

const (
	defaultMaxTrackedTools = 1000
	unknownToolMetricKey   = "__unknown__"
	overflowToolMetricKey  = "__other__"
)

type toolMetrics struct {
	mu          sync.RWMutex
	maxEntries  int
	totalCalls  uint64
	totalErrors uint64
	byTool      map[string]*toolMetricEntry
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

	m.mu.Lock()
	defer m.mu.Unlock()

	m.totalCalls++
	e, ok := m.byTool[toolName]
	if !ok {
		if len(m.byTool) >= m.maxEntries {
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
	e.lastCalledAt = now

	if errMsg != "" {
		m.totalErrors++
		e.errors++
		if len(errMsg) > 300 {
			errMsg = errMsg[:300] + "..."
		}
		e.lastError = errMsg
		e.lastErrorAt = now
	}
}

// Snapshot returns a sorted, point-in-time copy of all tool metrics.
func (m *toolMetrics) Snapshot() MetricsSnapshot {
	if m == nil {
		return MetricsSnapshot{}
	}
	m.mu.RLock()
	defer m.mu.RUnlock()

	tools := make([]ToolMetricSnapshot, 0, len(m.byTool))
	for name, e := range m.byTool {
		avgMs := 0.0
		if e.calls > 0 {
			avgMs = float64(e.totalLatencyNs) / float64(e.calls) / float64(time.Millisecond)
			// Round to 2 decimal places for clean JSON output.
			avgMs = float64(int64(avgMs*100+0.5)) / 100.0
		}
		snap := ToolMetricSnapshot{
			Tool:         name,
			Calls:        e.calls,
			Errors:       e.errors,
			AvgLatencyMs: avgMs,
			MaxLatencyMs: e.maxLatencyNs / int64(time.Millisecond),
			LastError:    e.lastError,
			LastCalledAt: e.lastCalledAt,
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
	if len(tools) > 100 {
		tools = tools[:100]
	}

	return MetricsSnapshot{
		TotalCalls:  m.totalCalls,
		TotalErrors: m.totalErrors,
		Tools:       tools,
	}
}
