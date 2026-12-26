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

// ErrUnknownModel means there is no route or model with this name and a price.
var ErrUnknownModel = errors.New("unknown model")

// Model identifies a model and its price at the time of the lookup.
type Model struct {
	ID          int64
	PriceID     int64
	Provider    string
	Name        string
	ContextSize int // in tokens
}

// The name is a route (several models, in order) or else a single model.
// The most recent price that has already started is the current one.
const findModelsQuery = `
WITH targets AS (
    SELECT model_id, position FROM routes WHERE name = $1
    UNION ALL
    SELECT id, 1 FROM models
    WHERE name = $1 AND NOT EXISTS (SELECT 1 FROM routes WHERE name = $1)
)
SELECT m.id, p.id, m.provider, m.name, m.context_size
FROM targets t
JOIN models m ON m.id = t.model_id
JOIN LATERAL (
    SELECT id FROM model_prices
    WHERE model_id = m.id AND valid_from <= now()
    ORDER BY valid_from DESC
    LIMIT 1
) p ON true
ORDER BY t.position`

// FindModels returns the models to try for this name, in order, or
// ErrUnknownModel.
func FindModels(ctx context.Context, pool *pgxpool.Pool, name string) ([]Model, error) {
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()

	rows, err := pool.Query(ctx, findModelsQuery, name)
	if err != nil {
		return nil, err
	}
	models, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Model])
	if err != nil {
		return nil, err
	}
	if len(models) == 0 {
		return nil, ErrUnknownModel
	}
	return models, nil
}
