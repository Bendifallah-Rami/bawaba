// Package usage saves what each request used and what it cost.
package usage

import (
	"context"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Bendifallah-Rami/bawaba/internal/budget"
)

// The values allowed in usage_events.status.
const (
	Completed = "completed"
	Cancelled = "cancelled" // the client left before the end
	Failed    = "failed"    // the model did not finish its answer
)

// Event describes one finished request.
type Event struct {
	RequestID    uuid.UUID
	KeyID        int64
	ModelID      int64
	PriceID      int64
	InputTokens  int
	OutputTokens int
	Latency      time.Duration
	Status       string
	FinishedAt   time.Time
	Reservation  budget.Reservation
}

// One statement saves many events. PostgreSQL calculates the cost, because
// NUMERIC is exact and a Go float is not. If we send an event twice after a
// network problem, the second one is ignored.
const insertQuery = `
INSERT INTO usage_events
    (request_id, api_key_id, model_id, input_tokens, output_tokens, cost_usd, latency_ms, status, created_at)
SELECT e.request_id::uuid, e.key_id, e.model_id, e.input, e.output,
       (e.input * p.input_usd_per_million + e.output * p.output_usd_per_million) / 1000000,
       e.latency, e.status, e.finished_at
FROM unnest($1::text[], $2::bigint[], $3::bigint[], $4::bigint[], $5::int[], $6::int[], $7::int[], $8::text[], $9::timestamptz[])
     AS e (request_id, key_id, model_id, price_id, input, output, latency, status, finished_at)
JOIN model_prices p ON p.id = e.price_id
ON CONFLICT (request_id) DO NOTHING`

const costQuery = `
SELECT request_id::text, ceil(cost_usd * 1000000000)::bigint
FROM usage_events
WHERE request_id = ANY ($1::text[]::uuid[])`

// save stores the events and returns the cost of each one in nano-dollars, by
// request ID.
func save(ctx context.Context, pool *pgxpool.Pool, events []Event) (map[string]int64, error) {
	var ids, statuses []string
	var keys, models, prices, latencies []int64
	var inputs, outputs []int
	var times []time.Time
	for _, e := range events {
		ids = append(ids, e.RequestID.String())
		keys = append(keys, e.KeyID)
		models = append(models, e.ModelID)
		prices = append(prices, e.PriceID)
		inputs = append(inputs, e.InputTokens)
		outputs = append(outputs, e.OutputTokens)
		latencies = append(latencies, e.Latency.Milliseconds())
		statuses = append(statuses, e.Status)
		times = append(times, e.FinishedAt)
	}

	_, err := pool.Exec(ctx, insertQuery, ids, keys, models, prices, inputs, outputs, latencies, statuses, times)
	if err != nil {
		return nil, err
	}

	rows, err := pool.Query(ctx, costQuery, ids)
	if err != nil {
		return nil, err
	}
	costs := make(map[string]int64, len(events))
	var id string
	var cost int64
	_, err = pgx.ForEachRow(rows, []any{&id, &cost}, func() error {
		costs[id] = cost
		return nil
	})
	return costs, err
}
