// Package usage saves what each request used and what it cost.
package usage

import (
	"context"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5/pgxpool"
)

const saveTimeout = 5 * time.Second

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
}

// PostgreSQL calculates the cost, because NUMERIC is exact and a Go float is not.
const saveQuery = `
INSERT INTO usage_events
    (request_id, api_key_id, model_id, input_tokens, output_tokens, cost_usd, latency_ms, status)
SELECT $1, $2, $3, $5::int, $6::int,
       ($5::int * p.input_usd_per_million + $6::int * p.output_usd_per_million) / 1000000,
       $7, $8
FROM model_prices p
WHERE p.id = $4
RETURNING ceil(cost_usd * 1000000000)::bigint`

// Save stores the event, even if ctx is already cancelled. It returns the cost in
// nano-dollars.
func Save(ctx context.Context, pool *pgxpool.Pool, e Event) (int64, error) {
	// When the client leaves, its context is cancelled, but the tokens must
	// still be billed. So we ignore that cancellation and use our own limit.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
	defer cancel()

	var cost int64
	err := pool.QueryRow(ctx, saveQuery, e.RequestID.String(), e.KeyID, e.ModelID, e.PriceID,
		e.InputTokens, e.OutputTokens, e.Latency.Milliseconds(), e.Status).Scan(&cost)
	return cost, err
}
