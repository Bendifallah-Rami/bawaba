package apikey

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrNotActive means the tenant is suspended, so it cannot get new keys.
var ErrNotActive = errors.New("tenant is not active")

// Create saves a new key, and its tenant if that does not exist yet. The key is
// returned only here: later, nobody can read it again. A limitPerMinute of 0
// means no limit.
func Create(ctx context.Context, pool *pgxpool.Pool, tenant string, limitPerMinute int) (key string, newTenant bool, err error) {
	key = New()
	// One transaction: if saving the key fails, a new tenant is not kept either.
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		newTenant, err = save(ctx, tx, tenant, Hash(key), limitPerMinute)
		return err
	})
	if err != nil {
		return "", false, err
	}
	return key, newTenant, nil
}

func save(ctx context.Context, tx pgx.Tx, tenant string, hash []byte, limit int) (newTenant bool, err error) {
	tag, err := tx.Exec(ctx,
		`INSERT INTO tenants (name) VALUES ($1) ON CONFLICT (name) DO NOTHING`, tenant)
	if err != nil {
		return false, fmt.Errorf("cannot create tenant: %w", err)
	}

	var id int64
	var status string
	err = tx.QueryRow(ctx, `SELECT id, status FROM tenants WHERE name = $1`, tenant).Scan(&id, &status)
	if err != nil {
		return false, fmt.Errorf("cannot read tenant: %w", err)
	}
	if status != "active" {
		return false, ErrNotActive
	}

	_, err = tx.Exec(ctx,
		`INSERT INTO api_keys (tenant_id, key_hash, rate_limit_per_minute) VALUES ($1, $2, NULLIF($3::int, 0))`,
		id, hash, limit)
	if err != nil {
		return false, fmt.Errorf("cannot save key: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}
