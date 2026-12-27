package admin

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Amounts are text, because PostgreSQL's NUMERIC is exact and a float is not.

type report struct {
	Month   string         `json:"month"`
	Tenants []tenantUsage  `json:"tenants"`
	Models  []modelUsage   `json:"models"`
	Days    []dayUsage     `json:"days"`
	Recent  []recentAnswer `json:"recent"`
}

type tenantUsage struct {
	ID           int64   `json:"id"`
	Name         string  `json:"name"`
	Status       string  `json:"status"`
	LimitUSD     *string `json:"limit_usd"` // null = no budget limit
	CostUSD      string  `json:"cost_usd"`
	Requests     int64   `json:"requests"`
	Failed       int64   `json:"failed"`
	InputTokens  int64   `json:"input_tokens"`
	OutputTokens int64   `json:"output_tokens"`
}

type modelUsage struct {
	Name         string `json:"name"`
	CostUSD      string `json:"cost_usd"`
	Requests     int64  `json:"requests"`
	Failed       int64  `json:"failed"`
	InputTokens  int64  `json:"input_tokens"`
	OutputTokens int64  `json:"output_tokens"`
	MedianMS     int64  `json:"median_ms"`
}

type dayUsage struct {
	Day      string `json:"day"`
	CostUSD  string `json:"cost_usd"`
	Requests int64  `json:"requests"`
}

type recentAnswer struct {
	CreatedAt    time.Time `json:"created_at"`
	Tenant       string    `json:"tenant"`
	Model        string    `json:"model"`
	Status       string    `json:"status"`
	InputTokens  int64     `json:"input_tokens"`
	OutputTokens int64     `json:"output_tokens"`
	CostUSD      string    `json:"cost_usd"`
	LatencyMS    int64     `json:"latency_ms"`
}

type keyInfo struct {
	ID             int64      `json:"id"`
	Tenant         string     `json:"tenant"`
	LimitPerMinute *int64     `json:"limit_per_minute"` // null = no limit
	CreatedAt      time.Time  `json:"created_at"`
	ExpiresAt      *time.Time `json:"expires_at"`
	RevokedAt      *time.Time `json:"revoked_at"`
	LastUsedAt     *time.Time `json:"last_used_at"`
}

const tenantsQuery = `
SELECT t.id, t.name, t.status, b.monthly_limit_usd::text AS limit_usd,
       COALESCE(sum(u.cost_usd), 0)::text AS cost_usd, count(u.id) AS requests,
       count(u.id) FILTER (WHERE u.status = 'failed') AS failed,
       COALESCE(sum(u.input_tokens), 0) AS input_tokens, COALESCE(sum(u.output_tokens), 0) AS output_tokens
FROM tenants t
LEFT JOIN budgets b ON b.tenant_id = t.id
LEFT JOIN api_keys k ON k.tenant_id = t.id
LEFT JOIN usage_events u ON u.api_key_id = k.id AND u.created_at >= $1 AND u.created_at < $2
GROUP BY t.id, b.monthly_limit_usd
ORDER BY COALESCE(sum(u.cost_usd), 0) DESC, t.name`

const modelsQuery = `
SELECT m.name, sum(u.cost_usd)::text AS cost_usd, count(*) AS requests,
       count(*) FILTER (WHERE u.status = 'failed') AS failed,
       sum(u.input_tokens) AS input_tokens, sum(u.output_tokens) AS output_tokens,
       percentile_cont(0.5) WITHIN GROUP (ORDER BY u.latency_ms)::bigint AS median_ms
FROM usage_events u
JOIN models m ON m.id = u.model_id
WHERE u.created_at >= $1 AND u.created_at < $2
GROUP BY m.id
ORDER BY sum(u.cost_usd) DESC, m.name`

// Days without requests are part of the answer too, with zeros.
const daysQuery = `
SELECT to_char(d.day, 'YYYY-MM-DD') AS day, COALESCE(sum(u.cost_usd), 0)::text AS cost_usd, count(u.id) AS requests
FROM generate_series($1::timestamptz AT TIME ZONE 'UTC', $2::timestamptz AT TIME ZONE 'UTC' - interval '1 day', interval '1 day') AS d (day)
LEFT JOIN usage_events u ON u.created_at >= $1 AND u.created_at < $2
     AND (u.created_at AT TIME ZONE 'UTC')::date = d.day::date
GROUP BY d.day
ORDER BY d.day`

const recentQuery = `
SELECT u.created_at, t.name AS tenant, m.name AS model, u.status, u.input_tokens, u.output_tokens,
       u.cost_usd::text AS cost_usd, u.latency_ms
FROM usage_events u
JOIN api_keys k ON k.id = u.api_key_id
JOIN tenants t ON t.id = k.tenant_id
JOIN models m ON m.id = u.model_id
WHERE u.created_at >= $1 AND u.created_at < $2
ORDER BY u.created_at DESC, u.id DESC
LIMIT 20`

const keysQuery = `
SELECT k.id, t.name AS tenant, k.rate_limit_per_minute AS limit_per_minute, k.created_at, k.expires_at, k.revoked_at,
       (SELECT max(u.created_at) FROM usage_events u WHERE u.api_key_id = k.id) AS last_used_at
FROM api_keys k
JOIN tenants t ON t.id = k.tenant_id
ORDER BY k.revoked_at IS NOT NULL, t.name, k.id`

// readReport returns the usage of one calendar month (UTC), like the budgets.
func readReport(ctx context.Context, pool *pgxpool.Pool, month time.Time) (*report, error) {
	from := time.Date(month.Year(), month.Month(), 1, 0, 0, 0, 0, time.UTC)
	to := from.AddDate(0, 1, 0)

	r := &report{Month: from.Format("2006-01")}
	// One read-only snapshot, so that all the numbers on the page agree.
	options := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	err := pgx.BeginTxFunc(ctx, pool, options, func(tx pgx.Tx) (err error) {
		if r.Tenants, err = rows[tenantUsage](ctx, tx, tenantsQuery, from, to); err != nil {
			return err
		}
		if r.Models, err = rows[modelUsage](ctx, tx, modelsQuery, from, to); err != nil {
			return err
		}
		if r.Days, err = rows[dayUsage](ctx, tx, daysQuery, from, to); err != nil {
			return err
		}
		r.Recent, err = rows[recentAnswer](ctx, tx, recentQuery, from, to)
		return err
	})
	return r, err
}

func readKeys(ctx context.Context, pool *pgxpool.Pool) ([]keyInfo, error) {
	return rows[keyInfo](ctx, pool, keysQuery)
}

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// rows reads every row into a T. Column names match field names.
func rows[T any](ctx context.Context, db querier, sql string, args ...any) ([]T, error) {
	result, err := db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(result, pgx.RowToStructByName[T])
}
