package cache

import (
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

func TestOneLeaderSharesItsAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var flights Flights
		var leaders, shared atomic.Int32
		release := make(chan struct{})

		var wg sync.WaitGroup
		for range 100 {
			wg.Go(func() {
				flight, leader := flights.Join("same")
				if leader {
					leaders.Add(1)
					<-release
					flights.Finish("same", &Answer{Body: []byte("hello")})
					return
				}
				<-flight.Done
				if string(flight.Answer.Body) == "hello" {
					shared.Add(1)
				}
			})
		}
		synctest.Wait() // everyone has joined
		close(release)
		wg.Wait()

		if leaders.Load() != 1 || shared.Load() != 99 {
			t.Fatalf("%d leaders and %d shared answers, want 1 and 99", leaders.Load(), shared.Load())
		}
		if _, leader := flights.Join("same"); !leader {
			t.Fatal("the finished flight is still there")
		}
	})
}
