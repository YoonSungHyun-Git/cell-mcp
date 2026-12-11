package cell

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/discovery"
)

func TestEventLogRingWindowAndLimit(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	l := newEventLog(3)
	l.nowFn = func() time.Time { return now }
	for i, text := range []string{"a", "b", "c", "d"} {
		now = time.Unix(1_000_000+int64(i)*60, 0)
		l.add(EventKindRestart, "srv", text)
	}
	got := l.snapshot(0, 0)
	if got.Capacity != 3 || len(got.Events) != 3 {
		t.Fatalf("capacity=%d len=%d", got.Capacity, len(got.Events))
	}
	if got.Events[0].Text != "d" || got.Events[2].Text != "b" || got.Events[0].Seq != 4 {
		t.Fatalf("want newest first and oldest dropped, got %+v", got.Events)
	}
	if n := len(l.snapshot(90*time.Second, 0).Events); n != 2 {
		t.Fatalf("90s window: %d events, want 2", n)
	}
	if n := len(l.snapshot(0, 1).Events); n != 1 {
		t.Fatalf("limit 1: %d events", n)
	}
	if n := len(newEventLog(5).snapshot(0, 0).Events); n != 0 {
		t.Fatalf("empty log returned %d events", n)
	}
}

func TestEventLogConcurrentAdd(t *testing.T) {
	l := newEventLog(50)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				l.add(EventKindHealth, "x", "y")
				_ = l.snapshot(time.Minute, 10)
			}
		}()
	}
	wg.Wait()
	if got := l.snapshot(0, 0); len(got.Events) != 50 || got.Events[0].Seq != 800 {
		t.Fatalf("len=%d newest seq=%d", len(got.Events), got.Events[0].Seq)
	}
}

func TestErrorWatchHysteresis(t *testing.T) {
	var w errorWatch
	t0 := time.Unix(0, 0)
	if ch := w.observe(t0, map[string][2]uint64{"a": {0, 0}}); len(ch) != 0 {
		t.Fatalf("first sample produced %v", ch)
	}
	ch := w.observe(t0.Add(30*time.Second), map[string][2]uint64{"a": {10, 3}})
	if len(ch) != 1 || !ch[0].failing || ch[0].errors != 3 {
		t.Fatalf("expected failing change, got %+v", ch)
	}
	if ch := w.observe(t0.Add(40*time.Second), map[string][2]uint64{"a": {12, 4}}); len(ch) != 0 {
		t.Fatalf("still failing should not repeat, got %+v", ch)
	}
	// A minute later only clean calls happened.
	if ch := w.observe(t0.Add(110*time.Second), map[string][2]uint64{"a": {112, 4}}); len(ch) != 1 || ch[0].failing {
		t.Fatalf("expected recovery, got %+v", ch)
	}
	// Few calls never trip the alarm, even at 100% failure.
	var w2 errorWatch
	w2.observe(t0, map[string][2]uint64{"b": {0, 0}})
	if ch := w2.observe(t0.Add(10*time.Second), map[string][2]uint64{"b": {2, 2}}); len(ch) != 0 {
		t.Fatalf("2 calls should not trip, got %+v", ch)
	}
}

func TestOrganelleEmitsBreakerAndRestartEvents(t *testing.T) {
	var mu sync.Mutex
	var kinds []string
	failing := func(config.ServerConfig, string, *slog.Logger) (mcp.Transport, error) {
		return nil, errors.New("connection refused")
	}
	health := config.HealthConfig{
		CheckInterval:  time.Second,
		ConnectTimeout: time.Second,
		CallTimeout:    time.Second,
		CircuitBreaker: config.CircuitBreakerConfig{FailureThreshold: 2, RecoveryTimeout: time.Minute},
		Restart:        config.RestartConfig{InitialBackoff: time.Millisecond, MaxBackoff: time.Millisecond, MaxRetries: 3},
	}
	org := newOrganelle(config.ServerConfig{Name: "flaky", Transport: config.TransportHTTP, URL: "http://127.0.0.1:9/mcp"},
		"static", health, "cell", "cell", "0", nil, failing, organelleCallbacks{
			onEvent: func(server, kind, text string) {
				mu.Lock()
				defer mu.Unlock()
				if server != "flaky" || text == "" {
					t.Errorf("bad event %q %q %q", server, kind, text)
				}
				kinds = append(kinds, kind)
			},
		})
	org.Start(context.Background())
	waitFor(t, func() bool { return org.Status().State == StateStopped })
	org.Stop()
	mu.Lock()
	defer mu.Unlock()
	joined := strings.Join(kinds, ",")
	if joined != "Restart,Breaker,Restart,Restart" {
		t.Fatalf("events = %s", joined)
	}
}

func TestStatusAccessNeverExposesToken(t *testing.T) {
	cfg := config.Default()
	cfg.Upstream.Address = "127.0.0.1:18080"
	cfg.Upstream.AuthToken = "super-secret-token-value"
	cfg.Policy.Deny = []string{"*__delete_*"}
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	st := c.Status()
	if !st.Access.TokenRequired || !st.Access.Loopback || st.Access.PolicyDeny[0] != "*__delete_*" {
		t.Fatalf("access = %+v", st.Access)
	}
	raw, _ := json.Marshal(st)
	if strings.Contains(string(raw), "super-secret-token-value") {
		t.Fatal("status JSON contains the auth token")
	}
}

func TestDiscoveryEventKinds(t *testing.T) {
	cases := map[string]string{
		"register-api": EventKindRegistered,
		"mdns":         EventKindPeer,
		"static":       EventKindConfig,
		"filewatch":    EventKindConfig,
		"docker":       EventKindDiscovery,
	}
	for src, want := range cases {
		if got := discoveryEventKind(src); got != want {
			t.Errorf("%s: %s, want %s", src, got, want)
		}
	}
	if !strings.Contains(discoveryRemovedText("register-api"), "lease") {
		t.Error("register-api removal should mention the lease")
	}
	_ = discovery.EventAdded
}

func TestClientToolCountMatchesToolsList(t *testing.T) {
	for _, mode := range []config.RoutingMode{config.RoutingModeDirect, config.RoutingModeMeta} {
		t.Run(string(mode), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cfg := config.Default()
			cfg.Routing.Mode = mode
			c, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			serverT, clientT := mcp.NewInMemoryTransports()
			ss, err := c.Server().Connect(ctx, serverT, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer ss.Close()
			cs, err := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "0"}, nil).Connect(ctx, clientT, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer cs.Close()
			res, err := cs.ListTools(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got := c.Status().ClientTools; got != len(res.Tools) {
				t.Fatalf("client_tools=%d, tools/list has %d", got, len(res.Tools))
			}
		})
	}
}
