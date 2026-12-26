package usage

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Bendifallah-Rami/bawaba/internal/budget"
)

const (
	queueSize    = 1000
	batchSize    = 100
	batchWait    = 200 * time.Millisecond // longest wait before a small batch is saved
	saveTimeout  = 5 * time.Second
	maxRetryWait = 5 * time.Second
	closeTimeout = 10 * time.Second
)

// Queue saves events in the background, many at a time, so that requests do not
// wait for PostgreSQL. After an event is saved, its budget reservation is
// replaced with the real cost.
type Queue struct {
	pool    *pgxpool.Pool
	budgets *budget.Budgets
	events  chan Event
	done    chan struct{} // closed when the worker has finished

	ctx    context.Context // cancelled when Close stops waiting
	cancel context.CancelFunc

	mu     sync.RWMutex // protects closed, and events from a send after close
	closed bool
}

// NewQueue starts the worker. Call Close to save what is left.
func NewQueue(pool *pgxpool.Pool, budgets *budget.Budgets) *Queue {
	ctx, cancel := context.WithCancel(context.Background())
	q := &Queue{
		pool:    pool,
		budgets: budgets,
		events:  make(chan Event, queueSize),
		done:    make(chan struct{}),
		ctx:     ctx,
		cancel:  cancel,
	}
	go q.work()
	return q
}

// Add gives an event to the worker. If the queue is full, the caller saves the
// event itself: that is slower, but billing data must not be dropped.
func (q *Queue) Add(e Event) {
	if !q.tryAdd(e) {
		if err := q.store([]Event{e}); err != nil {
			logLost(e, err)
		}
	}
}

func (q *Queue) tryAdd(e Event) bool {
	q.mu.RLock()
	defer q.mu.RUnlock()

	if q.closed {
		return false
	}
	select {
	case q.events <- e:
		return true
	default:
		return false
	}
}

// Close saves the remaining events, but waits only for a limited time.
func (q *Queue) Close() {
	q.mu.Lock()
	q.closed = true
	close(q.events)
	q.mu.Unlock()

	select {
	case <-q.done:
	case <-time.After(closeTimeout):
	}
	q.cancel()
	<-q.done
}

func (q *Queue) work() {
	defer close(q.done)
	for first := range q.events {
		q.storeWithRetry(q.collect(first))
	}
}

// collect waits a moment for more events, to save them together.
func (q *Queue) collect(first Event) []Event {
	batch := []Event{first}
	timer := time.After(batchWait)
	for len(batch) < batchSize {
		select {
		case e, ok := <-q.events:
			if !ok {
				return batch
			}
			batch = append(batch, e)
		case <-timer:
			return batch
		}
	}
	return batch
}

// storeWithRetry keeps trying while PostgreSQL has a problem.
func (q *Queue) storeWithRetry(batch []Event) {
	wait := 100 * time.Millisecond
	for {
		err := q.store(batch)
		if err == nil {
			return
		}

		// PostgreSQL refused the data itself. One bad event must not block the
		// others, so we save them one by one.
		var refused *pgconn.PgError
		if errors.As(err, &refused) && (strings.HasPrefix(refused.Code, "22") || strings.HasPrefix(refused.Code, "23")) {
			for _, e := range batch {
				if err := q.store([]Event{e}); err != nil {
					logLost(e, err)
				}
			}
			return
		}

		slog.Error("cannot save usage, trying again", "events", len(batch), "error", err)
		select {
		case <-time.After(wait):
			wait = min(wait*2, maxRetryWait)
		case <-q.ctx.Done():
			for _, e := range batch {
				logLost(e, err)
			}
			return
		}
	}
}

// store saves the events, then settles their budgets.
func (q *Queue) store(batch []Event) error {
	ctx, cancel := context.WithTimeout(context.Background(), saveTimeout)
	defer cancel()

	costs, err := save(ctx, q.pool, batch)
	if err != nil {
		return err
	}
	for _, e := range batch {
		cost, ok := costs[e.RequestID.String()]
		if !ok {
			logLost(e, errors.New("price not found"))
			continue
		}
		if err := q.budgets.Settle(ctx, e.Reservation, cost); err != nil {
			slog.Error("cannot settle budget", "request_id", e.RequestID, "cost_nano_usd", cost, "error", err)
		}
	}
	slog.Info("usage saved", "events", len(batch))
	return nil
}

// logLost writes everything needed to add the event by hand later.
func logLost(e Event, err error) {
	slog.Error("usage not saved", "request_id", e.RequestID, "key_id", e.KeyID, "model_id", e.ModelID,
		"price_id", e.PriceID, "input_tokens", e.InputTokens, "output_tokens", e.OutputTokens,
		"latency_ms", e.Latency.Milliseconds(), "status", e.Status, "finished_at", e.FinishedAt, "error", err)
}

// Len returns the number of events that wait to be saved.
func (q *Queue) Len() int {
	return len(q.events)
}
