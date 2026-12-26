// Package breaker stops calling a model that keeps failing, like a circuit
// breaker that cuts the power.
package breaker

import (
	"sync"
	"time"
)

const (
	maxFailures = 5                // in a row
	openTime    = 30 * time.Second // how long we stop calling
)

// Breaker watches one model. After maxFailures it opens: no calls for
// openTime. Then it allows one trial call: if it works, the breaker closes.
type Breaker struct {
	mu        sync.Mutex
	failures  int
	openUntil time.Time // zero = closed
	trial     bool      // a trial call is running
}

// Allow reports whether we can call the model. After true, the caller must call
// Success, Failure or Release.
func (b *Breaker) Allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.openUntil.IsZero() {
		return true
	}
	if b.trial || time.Now().Before(b.openUntil) {
		return false
	}
	b.trial = true
	return true
}

// Success closes the breaker.
func (b *Breaker) Success() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failures, b.openUntil, b.trial = 0, time.Time{}, false
}

// Failure counts a failure and opens the breaker if there were too many.
func (b *Breaker) Failure() {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.failures++
	if b.trial || (b.openUntil.IsZero() && b.failures >= maxFailures) {
		b.openUntil = time.Now().Add(openTime)
	}
	b.trial = false
}

// Release ends a call that says nothing about the model, for example because
// the client left.
func (b *Breaker) Release() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.trial = false
}

// Group holds one breaker per model. The zero value is ready to use.
type Group struct {
	breakers sync.Map // model ID -> *Breaker
}

// For returns the breaker of a model.
func (g *Group) For(modelID int64) *Breaker {
	b, _ := g.breakers.LoadOrStore(modelID, &Breaker{})
	return b.(*Breaker)
}
