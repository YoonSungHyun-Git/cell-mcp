package health

import (
	"testing"
	"time"
)

func TestCircuitBreakerTransitions(t *testing.T) {
	now := time.Now()
	cb := NewCircuitBreaker(2, 10*time.Second)
	cb.now = func() time.Time { return now }

	if !cb.Allow() {
		t.Fatal("closed breaker should allow")
	}
	if opened := cb.RecordFailure(); opened {
		t.Fatal("first failure should not open threshold=2 breaker")
	}
	if opened := cb.RecordFailure(); !opened {
		t.Fatal("second failure should open breaker")
	}
	if cb.State() != StateOpen {
		t.Fatalf("state = %s, want open", cb.State())
	}
	if cb.Allow() {
		t.Fatal("open breaker should reject before recovery timeout")
	}

	// Advance past recovery timeout -> half-open allows one probe.
	now = now.Add(11 * time.Second)
	if !cb.Allow() {
		t.Fatal("breaker should allow probe after recovery timeout")
	}
	if cb.State() != StateHalfOpen {
		t.Fatalf("state = %s, want half_open", cb.State())
	}
	if cb.Allow() {
		t.Fatal("half-open breaker should reject concurrent probe")
	}

	// Probe failure re-opens immediately.
	if opened := cb.RecordFailure(); !opened {
		t.Fatal("probe failure should re-open breaker")
	}
	if cb.State() != StateOpen {
		t.Fatalf("state = %s, want open", cb.State())
	}

	// Advance again and succeed -> closed.
	now = now.Add(11 * time.Second)
	if !cb.Allow() {
		t.Fatal("expected second probe to be allowed")
	}
	cb.RecordSuccess()
	if cb.State() != StateClosed {
		t.Fatalf("state = %s, want closed", cb.State())
	}
}

func TestBackoffBounds(t *testing.T) {
	b := NewBackoff(100*time.Millisecond, 1*time.Second)
	for attempt := 0; attempt < 10; attempt++ {
		d := b.Next(attempt)
		if d <= 0 || d > 1300*time.Millisecond {
			t.Fatalf("attempt %d: delay %v out of expected bounds", attempt, d)
		}
	}
}
