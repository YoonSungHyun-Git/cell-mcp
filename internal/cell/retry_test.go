package cell

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
)

func TestOrganelleRetryNowSkipsBackoff(t *testing.T) {
	var attempts atomic.Int32
	failing := func(config.ServerConfig, string, *slog.Logger) (mcp.Transport, error) {
		attempts.Add(1)
		return nil, errors.New("connection refused")
	}
	health := config.HealthConfig{
		CheckInterval:  time.Second,
		ConnectTimeout: time.Second,
		CallTimeout:    time.Second,
		CircuitBreaker: config.CircuitBreakerConfig{FailureThreshold: 1, RecoveryTimeout: time.Minute},
		Restart:        config.RestartConfig{InitialBackoff: time.Hour, MaxBackoff: time.Hour},
	}
	org := newOrganelle(config.ServerConfig{Name: "flaky", Transport: config.TransportHTTP, URL: "http://127.0.0.1:9/mcp"},
		"static", health, "cell", "cell", "0", nil, failing, organelleCallbacks{})

	if org.RetryNow() {
		t.Fatal("RetryNow must report false before the organelle waits to reconnect")
	}
	org.Start(context.Background())
	defer org.Stop()

	waitFor(t, func() bool { return org.Status().NextRetryAt != nil })
	st := org.Status()
	if st.State != StateIsolated || attempts.Load() != 1 {
		t.Fatalf("after first failure: state=%s attempts=%d", st.State, attempts.Load())
	}
	if until := time.Until(*st.NextRetryAt); until < 50*time.Minute {
		t.Fatalf("next_retry_at should reflect the one-hour backoff, got %v", until)
	}

	if !org.RetryNow() {
		t.Fatal("RetryNow must report true while waiting to reconnect")
	}
	waitFor(t, func() bool { return attempts.Load() >= 2 })
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met within 5s")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
