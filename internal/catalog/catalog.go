// Package catalog finds the models that Bawaba offers and their prices.
package catalog

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const lookupTimeout = 5 * time.Second

// ErrUnknownModel means the model does not exist or has no price yet.
var ErrUnknownModel = errors.New("unknown model")

// Model identifies a model and its price at the time of the lookup.
type Model struct {
	ID          int64
	PriceID     int64
	Provider    string
	ContextSize int // in tokens
}

// The most recent price that has already started is the current one.
// Model names must be different for each provider, because clients send only the name.
const findModelQuery = `
SELECT m.id, p.id, m.provider, m.context_size
FROM models m
JOIN model_prices p ON p.model_id = m.id
WHERE m.name = $1 AND p.valid_from <= now()
ORDER BY p.valid_from DESC
LIMIT 1`

// FindModel returns the model with this name, or ErrUnknownModel.
func FindModel(ctx context.Context, pool *pgxpool.Pool, name string) (Model, error) {
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()

	var m Model
	err := pool.QueryRow(ctx, findModelQuery, name).Scan(&m.ID, &m.PriceID, &m.Provider, &m.ContextSize)
	if errors.Is(err, pgx.ErrNoRows) {
		return Model{}, ErrUnknownModel
	}
	return m, err
}
