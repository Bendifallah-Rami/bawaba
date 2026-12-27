package usage

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"
	"uuid"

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
	settleWait   = time.Second // between two tries to settle budgets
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

	unsettled unsettled
}

// settlement is the real cost of an event that is already saved.
type settlement struct {
	requestID   uuid.UUID
	reservation budget.Reservation
	cost        int64 // nano-dollars
}

// unsettled holds the settlements that failed because Redis had a problem.
type unsettled struct {
	mu   sync.Mutex
	list []settlement
	done chan struct{} // closed when the last try is over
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
	q.unsettled.done = make(chan struct{})
	go q.work()
	go q.settleAgain()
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
	<-q.unsettled.done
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
		if !e.Reservation.Empty() {
			q.settle(ctx, settlement{e.RequestID, e.Reservation, cost})
		}
	}
	slog.Info("usage saved", "events", len(batch))
	return nil
}

// settle updates the budget counter, or keeps the settlement for later. Without
// that, the reservation would expire and the money would look unspent.
func (q *Queue) settle(ctx context.Context, s settlement) {
	q.unsettled.mu.Lock()
	redisWorks := len(q.unsettled.list) == 0
	q.unsettled.mu.Unlock()

	if redisWorks { // if not, do not wait for a timeout with every event
		err := q.budgets.Settle(ctx, s.reservation, s.cost, false)
		if err == nil {
			return
		}
		slog.Error("cannot settle budget, trying again later", "request_id", s.requestID, "cost_nano_usd", s.cost, "error", err)
	}

	q.unsettled.mu.Lock()
	defer q.unsettled.mu.Unlock()
	q.unsettled.list = append(q.unsettled.list, s)
}

// settleAgain retries the failed settlements until Close. The list stays small:
// while Redis is down, no new request with a budget is accepted.
func (q *Queue) settleAgain() {
	defer close(q.unsettled.done)
	ticker := time.NewTicker(settleWait)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			q.settleList()
		case <-q.ctx.Done(): // closing: one last try
			for _, s := range q.settleList() {
				slog.Error("budget not settled", "request_id", s.requestID, "cost_nano_usd", s.cost)
			}
			return
		}
	}
}

// settleList stops at the first error, because the others would fail too. It
// returns what is left.
func (q *Queue) settleList() []settlement {
	for {
		q.unsettled.mu.Lock()
		list := q.unsettled.list
		q.unsettled.mu.Unlock()

		if len(list) == 0 || q.budgets.Settle(context.Background(), list[0].reservation, list[0].cost, true) != nil {
			return list
		}
		slog.Info("budget settled late", "request_id", list[0].requestID)

		// Only this function removes items, so the first one is still the same.
		q.unsettled.mu.Lock()
		q.unsettled.list = q.unsettled.list[1:]
		q.unsettled.mu.Unlock()
	}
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
