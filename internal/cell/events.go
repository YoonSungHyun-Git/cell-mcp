package cell

import (
	"fmt"
	"sync"
	"time"
)

// Activity event kinds shown on the dashboard.
const (
	EventKindBreaker    = "Breaker"
	EventKindRestart    = "Restart"
	EventKindHealth     = "Health"
	EventKindErrors     = "Errors"
	EventKindRegistered = "Registered"
	EventKindPeer       = "Peer"
	EventKindRouting    = "Routing"
	EventKindConfig     = "Config"
	EventKindDiscovery  = "Discovery"
	EventKindServer     = "Server"
)

const defaultEventCapacity = 500

// dataPlaneToolCount is the number of cell__ref_* tools registered when the data plane is on.
const dataPlaneToolCount = 4

// ActivityEvent is one notable change in the gateway: a breaker opening, a reconnect,
// a server joining or leaving, a routing mode switch, and so on.
type ActivityEvent struct {
	Seq    uint64    `json:"seq"`
	TS     time.Time `json:"ts"`
	Kind   string    `json:"kind"`
	Server string    `json:"server,omitempty"`
	Text   string    `json:"text"`
}

// ActivitySnapshot is the payload of GET /api/v1/events.
type ActivitySnapshot struct {
	Capacity int             `json:"capacity"`
	Events   []ActivityEvent `json:"events"` // newest first
}

// eventLog is a fixed-size ring of recent activity events.
type eventLog struct {
	mu    sync.Mutex
	buf   []ActivityEvent
	next  int
	full  bool
	seq   uint64
	nowFn func() time.Time
}

func newEventLog(capacity int) *eventLog {
	if capacity <= 0 {
		capacity = defaultEventCapacity
	}
	return &eventLog{buf: make([]ActivityEvent, capacity), nowFn: time.Now}
}

func (l *eventLog) add(kind, server, text string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seq++
	l.buf[l.next] = ActivityEvent{Seq: l.seq, TS: l.nowFn(), Kind: kind, Server: server, Text: text}
	l.next = (l.next + 1) % len(l.buf)
	if l.next == 0 {
		l.full = true
	}
}

// snapshot returns events newer than window (0 = all kept), newest first, at most limit (0 = no limit).
func (l *eventLog) snapshot(window time.Duration, limit int) ActivitySnapshot {
	out := ActivitySnapshot{Capacity: len(l.buf), Events: []ActivityEvent{}}
	if l == nil {
		return out
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	n := l.next
	if l.full {
		n = len(l.buf)
	}
	var cutoff time.Time
	if window > 0 {
		cutoff = l.nowFn().Add(-window)
	}
	for i := 0; i < n; i++ {
		idx := (l.next - 1 - i + len(l.buf)) % len(l.buf)
		ev := l.buf[idx]
		if window > 0 && ev.TS.Before(cutoff) {
			break
		}
		out.Events = append(out.Events, ev)
		if limit > 0 && len(out.Events) >= limit {
			break
		}
	}
	return out
}

func countPhrase(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// recordEvent appends an activity event and mirrors it to the debug log.
func (c *Cell) recordEvent(kind, server, text string) {
	c.events.add(kind, server, text)
	c.logger.Debug("activity", "kind", kind, "server", server, "text", text)
}

// Activity returns recent activity events, newest first.
func (c *Cell) Activity(window time.Duration, limit int) ActivitySnapshot {
	return c.events.snapshot(window, limit)
}

// errorWatch turns per-server error rates into Errors events with hysteresis,
// so a failing server produces one event when it crosses the threshold and one when it recovers.
type errorWatch struct {
	mu      sync.Mutex
	samples []errorSample
	flagged map[string]bool
}

type errorSample struct {
	at     time.Time
	totals map[string][2]uint64 // calls, errors
}

const (
	errorWatchWindow  = time.Minute
	errorWatchMinCall = 5
	errorWatchOn      = 0.10
	errorWatchOff     = 0.05
)

type errorChange struct {
	server  string
	failing bool
	calls   uint64
	errors  uint64
}

func (w *errorWatch) observe(now time.Time, totals map[string][2]uint64) []errorChange {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.flagged == nil {
		w.flagged = map[string]bool{}
	}
	w.samples = append(w.samples, errorSample{at: now, totals: totals})
	// Keep the newest sample at or before the window start as the baseline.
	for len(w.samples) > 2 && !w.samples[1].at.After(now.Add(-errorWatchWindow)) {
		w.samples = w.samples[1:]
	}
	base := w.samples[0]
	if base.at.Equal(now) {
		return nil
	}
	var changes []errorChange
	for server, cur := range totals {
		prev := base.totals[server]
		calls := cur[0] - min(cur[0], prev[0])
		errs := cur[1] - min(cur[1], prev[1])
		rate := 0.0
		if calls > 0 {
			rate = float64(errs) / float64(calls)
		}
		switch {
		case !w.flagged[server] && calls >= errorWatchMinCall && rate >= errorWatchOn:
			w.flagged[server] = true
			changes = append(changes, errorChange{server: server, failing: true, calls: calls, errors: errs})
		case w.flagged[server] && calls > 0 && rate < errorWatchOff:
			delete(w.flagged, server)
			changes = append(changes, errorChange{server: server, failing: false, calls: calls, errors: errs})
		}
	}
	return changes
}
