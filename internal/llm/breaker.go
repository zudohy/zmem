package llm

import (
	"sync"
	"time"
)

// Breaker is a minimal circuit breaker for an LLM endpoint (design V3.3 §3).
// After threshold consecutive failures it opens for cooldown; the first call
// afterwards is a half-open probe that closes on success and reopens on
// failure. It is process-local by design: a restart resets a short-window
// breaker, which is exactly what a local-first daemon wants.
type Breaker struct {
	mu          sync.Mutex
	threshold   int
	cooldown    time.Duration
	consecutive int
	openUntil   time.Time
	probing     bool
}

func NewBreaker(threshold int, cooldown time.Duration) *Breaker {
	if threshold <= 0 {
		threshold = 5
	}
	if cooldown <= 0 {
		cooldown = 60 * time.Second
	}
	return &Breaker{threshold: threshold, cooldown: cooldown}
}

// Allow reports whether one call may proceed. Closed state allows all; open
// state allows none; half-open allows exactly one probe.
func (b *Breaker) Allow() bool {
	if b == nil {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	if b.openUntil.IsZero() {
		return true
	}
	if now.Before(b.openUntil) {
		return false
	}
	if b.probing {
		return false
	}
	b.probing = true
	return true
}

// Success closes the breaker.
func (b *Breaker) Success() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.consecutive = 0
	b.openUntil = time.Time{}
	b.probing = false
}

// Failure counts one failed call and opens the breaker at the threshold.
func (b *Breaker) Failure() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.consecutive++
	b.probing = false
	if b.consecutive >= b.threshold {
		b.openUntil = time.Now().Add(b.cooldown)
	}
}

// Open reports whether the breaker is currently open (not probing).
func (b *Breaker) Open() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return !b.openUntil.IsZero() && time.Now().Before(b.openUntil)
}
