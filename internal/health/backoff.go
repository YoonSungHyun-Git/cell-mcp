package health

import (
	"math/rand/v2"
	"time"
)

// Backoff computes exponential retry delays with +/- 20% jitter.
type Backoff struct {
	Initial time.Duration
	Max     time.Duration
}

// NewBackoff returns a Backoff bounded by initial and max durations.
func NewBackoff(initial, max time.Duration) Backoff {
	if initial <= 0 {
		initial = time.Second
	}
	if max < initial {
		max = initial
	}
	return Backoff{Initial: initial, Max: max}
}

// Next returns the backoff duration for the given zero-based attempt index.
func (b Backoff) Next(attempt int) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	delay := b.Initial
	for i := 0; i < attempt; i++ {
		if delay >= b.Max/2 {
			delay = b.Max
			break
		}
		delay *= 2
	}
	if delay > b.Max {
		delay = b.Max
	}
	// Apply +/- 20% jitter to avoid thundering herds when multiple organelles restart.
	jitterFactor := 0.8 + rand.Float64()*0.4
	jittered := time.Duration(float64(delay) * jitterFactor)
	if jittered <= 0 {
		return time.Millisecond
	}
	return jittered
}
