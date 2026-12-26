package breaker

import (
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func fail(b *Breaker, times int) {
	for range times {
		b.Failure()
	}
}

func TestOpensAfterFailuresInARow(t *testing.T) {
	var b Breaker
	fail(&b, maxFailures-1)
	if !b.Allow() {
		t.Fatal("opened too early")
	}
	b.Success() // starts the count again
	fail(&b, maxFailures-1)
	if !b.Allow() {
		t.Fatal("a success did not reset the count")
	}
	b.Failure()
	if b.Allow() {
		t.Fatal("still closed after too many failures")
	}
}

// synctest uses a fake clock, so these sleeps take no real time.
func TestAllowsOneTrial(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var b Breaker
		fail(&b, maxFailures)
		time.Sleep(openTime)

		var allowed atomic.Int32
		var wg sync.WaitGroup
		for range 100 {
			wg.Go(func() {
				if b.Allow() {
					allowed.Add(1)
				}
			})
		}
		wg.Wait()
		if allowed.Load() != 1 {
			t.Fatalf("%d trials allowed, want 1", allowed.Load())
		}

		b.Failure()
		if b.Allow() {
			t.Fatal("closed after a failed trial")
		}
		time.Sleep(openTime)
		if !b.Allow() {
			t.Fatal("no second trial")
		}
		b.Release() // the client left during the trial
		if !b.Allow() {
			t.Fatal("a released trial blocks the breaker")
		}
		b.Success()
		if !b.Allow() || !b.Allow() {
			t.Fatal("still open after a good trial")
		}
	})
}
