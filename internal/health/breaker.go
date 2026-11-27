package health

import (
	"sync"
	"time"
)

// State represents the homeostasis circuit breaker state for a downstream server.
type State string

const (
	StateClosed   State = "closed"    // Healthy: requests flow normally.
	StateOpen     State = "open"      // Isolated: requests fail fast while healing runs.
	StateHalfOpen State = "half_open" // Probing: a single trial request tests recovery.
)

// BreakerStats is a point-in-time snapshot of a CircuitBreaker.
type BreakerStats struct {
	State               State     `json:"state"`
	ConsecutiveFailures int       `json:"consecutive_failures"`
	TotalFailures       uint64    `json:"total_failures"`
	TotalSuccesses      uint64    `json:"total_successes"`
	LastFailureAt       time.Time `json:"last_failure_at,omitempty"`
}

// CircuitBreaker isolates unhealthy downstream MCP servers so one failing
// server cannot stall or crash the rest of the Cell.
type CircuitBreaker struct {
	mu               sync.Mutex
	failureThreshold int
	recoveryTimeout  time.Duration
	now              func() time.Time

	state               State
	consecutiveFailures int
	totalFailures       uint64
	totalSuccesses      uint64
	openedAt            time.Time
	lastFailureAt       time.Time
	halfOpenInFlight    bool
}

// NewCircuitBreaker constructs a CircuitBreaker with the given threshold and recovery timeout.
func NewCircuitBreaker(failureThreshold int, recoveryTimeout time.Duration) *CircuitBreaker {
	if failureThreshold <= 0 {
		failureThreshold = 3
	}
	if recoveryTimeout <= 0 {
		recoveryTimeout = 30 * time.Second
	}
	return &CircuitBreaker{
		failureThreshold: failureThreshold,
		recoveryTimeout:  recoveryTimeout,
		now:              time.Now,
		state:            StateClosed,
	}
}

// Allow reports whether a request is permitted to proceed to the downstream server.
func (cb *CircuitBreaker) Allow() bool {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	switch cb.state {
	case StateClosed:
		return true
	case StateOpen:
		if cb.now().Sub(cb.openedAt) >= cb.recoveryTimeout {
			cb.state = StateHalfOpen
			cb.halfOpenInFlight = true
			return true
		}
		return false
	case StateHalfOpen:
		if cb.halfOpenInFlight {
			return false
		}
		cb.halfOpenInFlight = true
		return true
	default:
		return false
	}
}

// RecordSuccess transitions the breaker back to Closed and resets consecutive failures.
func (cb *CircuitBreaker) RecordSuccess() {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	cb.totalSuccesses++
	cb.consecutiveFailures = 0
	cb.halfOpenInFlight = false
	cb.state = StateClosed
}

// RecordFailure increments failure counters and opens the breaker if threshold is reached.
// Returns true if this failure caused a transition to StateOpen.
func (cb *CircuitBreaker) RecordFailure() bool {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	now := cb.now()
	cb.totalFailures++
	cb.consecutiveFailures++
	cb.lastFailureAt = now

	if cb.state == StateHalfOpen {
		cb.halfOpenInFlight = false
		cb.state = StateOpen
		cb.openedAt = now
		return true
	}

	if cb.state == StateClosed && cb.consecutiveFailures >= cb.failureThreshold {
		cb.state = StateOpen
		cb.openedAt = now
		return true
	}
	return false
}

// ForceOpen immediately isolates the downstream server (e.g., on process crash).
func (cb *CircuitBreaker) ForceOpen() {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	cb.state = StateOpen
	cb.openedAt = cb.now()
	cb.halfOpenInFlight = false
}

// Reset restores the breaker to Closed (e.g., after a fresh successful reconnect).
func (cb *CircuitBreaker) Reset() {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	cb.state = StateClosed
	cb.consecutiveFailures = 0
	cb.halfOpenInFlight = false
}

// State returns the current breaker state.
func (cb *CircuitBreaker) State() State {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	return cb.state
}

// Stats returns a thread-safe snapshot of breaker counters and state.
func (cb *CircuitBreaker) Stats() BreakerStats {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	return BreakerStats{
		State:               cb.state,
		ConsecutiveFailures: cb.consecutiveFailures,
		TotalFailures:       cb.totalFailures,
		TotalSuccesses:      cb.totalSuccesses,
		LastFailureAt:       cb.lastFailureAt,
	}
}
