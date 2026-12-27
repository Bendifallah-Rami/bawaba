package proxy

import (
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// These tests break one part and check what the client gets and what is billed.

func TestRedisStopped(t *testing.T) {
	t.Parallel()
	g := newGateway(t, "1")
	g.main.behave = words("main", 3, done)
	g.network.stop()

	// We cannot check the budget, so we must not spend money.
	if a := g.ask(budgetKey, true); a.status != http.StatusServiceUnavailable {
		t.Errorf("tenant with a budget: got %d, want 503", a.status)
	}
	if calls := g.main.calls.Load(); calls != 0 {
		t.Errorf("the model was called %d times", calls)
	}
	// The rate limit is skipped, so tenants without a budget still work.
	if a := g.ask(freeKey, true); a.status != http.StatusOK || !a.complete {
		t.Errorf("tenant without a budget: got %+v, want a complete 200", a)
	}

	g.network.start(t)
	if a := g.ask(budgetKey, true); a.status != http.StatusOK {
		t.Errorf("after Redis came back: got %d, want 200", a.status)
	}
	g.saved(2)
	g.counterMatches()
}

func TestRedisHangs(t *testing.T) {
	t.Parallel()
	g := newGateway(t, "1")
	g.main.behave = words("main", 3, done)
	g.ask(freeKey, true) // opens the connections
	g.network.freeze()
	defer g.network.unfreeze()

	// The rate limit waits at most 0.5 s.
	if a := g.ask(freeKey, true); a.status != http.StatusOK || a.took > 2*time.Second {
		t.Errorf("tenant without a budget: got %d after %s, want 200 in less than 2 s", a.status, a.took)
	}
	// The budget check waits at most 5 s more.
	if a := g.ask(budgetKey, true); a.status != http.StatusServiceUnavailable || a.took > 7*time.Second {
		t.Errorf("tenant with a budget: got %d after %s, want 503 in less than 7 s", a.status, a.took)
	}
}

func TestRedisStopsDuringAnswer(t *testing.T) {
	t.Parallel()
	for name, losesData := range map[string]bool{"and keeps its data": false, "and loses its data": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newGateway(t, "1")
			g.main.behave = words("main", 3, func(w http.ResponseWriter, r *http.Request) {
				g.network.stop()
				done(w, r)
			})

			if a := g.ask(budgetKey, true); a.status != http.StatusOK || !a.complete {
				t.Errorf("got %+v, want a complete 200", a)
			}
			g.saved(1)
			time.Sleep(2 * time.Second) // the gateway tries to update the counter and fails

			if losesData {
				g.redis.FlushAll()
			}
			g.main.behave = words("main", 3, done)
			g.network.start(t)
			g.ask(budgetKey, true)
			g.saved(2)
			g.counterMatches()

			// Later, old reservations expire. The money that was really spent
			// must still be counted.
			g.redis.SetTime(time.Now().Add(2 * time.Hour))
			g.ask(budgetKey, true)
			g.saved(3)
			g.counterMatches()
		})
	}
}

// Before the first word, another model can still answer.
func TestModelFailsBeforeFirstWord(t *testing.T) {
	t.Parallel()
	halfJSON := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", "1000")
		w.Write([]byte(`{"choices":[{"message":{"content":"main`))
	}
	tests := map[string]struct {
		behave http.HandlerFunc
		stream bool
	}{
		"never answers":            {silent, true},
		"starts but sends no word": {words("main", 0, silent), true},
		"crashes":                  {crash, true},
		"normal answer is cut":     {halfJSON, false},
		"normal answer is slow":    {silent, false},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newGateway(t, "1")
			g.main.behave = test.behave

			a := g.ask(budgetKey, test.stream)
			if a.status != http.StatusOK || !a.complete || !strings.Contains(a.body, "backup") || strings.Contains(a.body, "main") {
				t.Errorf("got %+v, want the complete answer of the backup model only", a)
			}
			if status, _ := g.saved(1); status != "completed" {
				t.Errorf("saved as %q, want completed", status)
			}
			g.counterMatches()
		})
	}
}

func TestEveryModelIsSlow(t *testing.T) {
	t.Parallel()
	g := newGateway(t, "1")
	g.main.behave, g.backup.behave = silent, silent

	if a := g.ask(budgetKey, true); a.status != http.StatusBadGateway || a.took > 2*time.Second {
		t.Errorf("got %d after %s, want 502 in less than 2 s", a.status, a.took)
	}
	if status, output := g.saved(1); status != "failed" || output != 0 {
		t.Errorf("saved as %q with %d output tokens, want failed with 0", status, output)
	}
	g.counterMatches()
}

// After the first word it is too late to switch: the client must learn that the
// answer is not complete, and pays only for what it received.
func TestModelFailsDuringAnswer(t *testing.T) {
	t.Parallel()
	for name, ending := range map[string]http.HandlerFunc{
		"crashes":              crash,
		"becomes silent":       silent,
		"ends without [DONE]":  stopEarly,
		"ends inside an event": func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(`data: {"choi`)) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newGateway(t, "1")
			g.main.behave = words("main", 2, ending)

			a := g.ask(budgetKey, true)
			if a.status != http.StatusOK || strings.Count(a.body, "main") != 2 {
				t.Errorf("got %+v, want 200 and the 2 words", a)
			}
			if a.complete || strings.Contains(a.body, "[DONE]") {
				t.Error("the client cannot see that the answer is not complete")
			}
			if !strings.HasSuffix(a.body, "\n\n") || !strings.Contains(a.body, `data: {"error"`) || strings.Contains(a.body, "choi\"") {
				t.Errorf("no error event at the end of the stream: %q", a.body)
			}
			if g.backup.calls.Load() != 0 {
				t.Error("two answers were mixed")
			}
			// "main main " has 10 characters, so about 3 tokens.
			if status, output := g.saved(1); status != "failed" || output != 3 {
				t.Errorf("saved as %q with %d output tokens, want failed with 3", status, output)
			}
			g.counterMatches()
		})
	}
}

// A long answer is normal. Only silence is a problem.
func TestSlowButAliveIsNotCut(t *testing.T) {
	t.Parallel()
	g := newGateway(t, "1")
	step := idleTimeout / 2
	g.main.behave = words("main", 1, slowly(step, words("main", 1, slowly(step, words("main", 1,
		slowly(step, words("main", 1, slowly(step, done))))))))

	a := g.ask(budgetKey, true)
	if !a.complete || strings.Count(a.body, "main") != 4 || a.took < 2*idleTimeout-50*time.Millisecond {
		t.Errorf("got %+v, want the 4 words", a)
	}
	if status, _ := g.saved(1); status != "completed" {
		t.Errorf("saved as %q, want completed", status)
	}
}

// The main promise of the project, with models that fail all the time.
func TestBudgetHoldsWhileModelsFail(t *testing.T) {
	t.Parallel()
	const limit = 3_000_000 // nano-dollars = $0.003
	g := newGateway(t, "0.003")
	g.main.behave = func(w http.ResponseWriter, r *http.Request) {
		endings := []http.HandlerFunc{done, crash, stopEarly, slowly(100*time.Millisecond, done)}
		words("main", rand.N(4), endings[rand.N(len(endings))])(w, r)
	}

	var mu sync.Mutex
	statuses := map[int]int{}
	var wg sync.WaitGroup
	for range 100 {
		wg.Go(func() {
			a := g.ask(budgetKey, true)
			mu.Lock()
			defer mu.Unlock()
			statuses[a.status]++
		})
	}
	wg.Wait()

	accepted := 100 - statuses[http.StatusPaymentRequired]
	t.Logf("statuses: %v", statuses)
	if accepted == 0 || accepted == 100 || statuses[http.StatusServiceUnavailable] > 0 {
		t.Errorf("the test must accept some requests and refuse others: %v", statuses)
	}
	g.saved(accepted)
	if spent := g.spent(); spent > limit {
		t.Errorf("spent %d, limit %d", spent, limit)
	}
	g.counterMatches()
}
