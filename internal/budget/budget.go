// Package budget makes sure tenants do not spend more than their monthly budget.
//
// Before a request, Reserve blocks its highest possible cost. After it, Settle
// replaces that amount with the real cost.
//
// Redis holds two keys per tenant and month:
//   - a counter: money spent plus money reserved, in nano-dollars
//     (1 USD = 1,000,000,000). Whole numbers are exact.
//   - the open reservations, sorted by expiry time. If the gateway crashes, its
//     reservations expire and the money becomes available again.
package budget

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

const (
	timeout        = 5 * time.Second
	counterTTL     = 32 * 24 * time.Hour // longer than any month
	reservationTTL = time.Hour           // longer than any normal answer
)

// ErrExceeded means the budget left cannot cover the request.
var ErrExceeded = errors.New("budget exceeded")

// Budgets reserves money from tenant budgets.
type Budgets struct {
	pool  *pgxpool.Pool
	redis *redis.Client
}

func New(pool *pgxpool.Pool, client *redis.Client) *Budgets {
	return &Budgets{pool: pool, redis: client}
}

// Reservation is money blocked for one request. It is empty if the tenant has
// no budget limit.
type Reservation struct {
	keys   []string // counter, open reservations
	id     string   // "<request ID>:<amount>"
	Amount int64    // nano-dollars
}

// Empty reports whether nothing was reserved.
func (r Reservation) Empty() bool {
	return r.id == ""
}

// reserveScript checks the budget and blocks the money in one step, so parallel
// requests cannot all see the same money. Returns 1 = reserved, 0 = not enough
// money, -1 = the counter does not exist yet.
var reserveScript = redis.NewScript(`
local counter, open = KEYS[1], KEYS[2]
local id, amount, limit, ttl, openTTL = ARGV[1], ARGV[2], ARGV[3], ARGV[4], ARGV[5]

if redis.call('EXISTS', counter) == 0 then
    return -1
end
if redis.call('ZSCORE', open, id) then
    return 1 -- already done: the Redis client can send a script twice
end

-- Give back the money of expired reservations.
local time = redis.call('TIME')
local now = time[1] * 1000 + math.floor(time[2] / 1000)
for _, old in ipairs(redis.call('ZRANGEBYSCORE', open, '-inf', now)) do
    redis.call('DECRBY', counter, string.match(old, '%d+$'))
    redis.call('ZREM', open, old)
end

if tonumber(redis.call('GET', counter)) + tonumber(amount) > tonumber(limit) then
    return 0
end
redis.call('INCRBY', counter, amount)
redis.call('ZADD', open, now + ttl, id)
redis.call('PEXPIRE', open, openTTL)
return 1
`)

// settleScript replaces the reserved amount with the real cost.
//
// If the reservation is gone on the first try, its money was given back, so the
// full cost is added. On a later try, either the first try worked and only its
// answer was lost, or the counter was rebuilt from PostgreSQL. In both cases
// the cost is already counted.
var settleScript = redis.NewScript(`
local counter, open = KEYS[1], KEYS[2]
local id, difference, cost, again = ARGV[1], ARGV[2], ARGV[3], ARGV[4]

if redis.call('EXISTS', counter) == 0 then
    return -- it will be rebuilt from PostgreSQL, which already has this cost
end
if redis.call('ZREM', open, id) == 1 then
    redis.call('INCRBY', counter, difference)
elseif again == '0' then
    redis.call('INCRBY', counter, cost)
end
`)

// createScript creates the counter if it is missing. Older reservations are not
// part of the new counter, so they are removed.
var createScript = redis.NewScript(`
if redis.call('SET', KEYS[1], ARGV[1], 'NX', 'PX', ARGV[2]) then
    redis.call('DEL', KEYS[2])
end
`)

// The highest possible cost among the candidates and the tenant's limit, both in
// nano-dollars. PostgreSQL calculates them, because NUMERIC is exact.
const limitQuery = `
SELECT ceil(max(c.input * p.input_usd_per_million + c.output * p.output_usd_per_million) * 1000)::bigint,
       (b.monthly_limit_usd * 1000000000)::bigint
FROM budgets b,
     unnest($2::bigint[], $3::int[], $4::int[]) AS c (price_id, input, output)
     JOIN model_prices p ON p.id = c.price_id
WHERE b.tenant_id = $1
GROUP BY b.monthly_limit_usd`

const spentQuery = `
SELECT COALESCE(ceil(sum(u.cost_usd) * 1000000000), 0)::bigint
FROM usage_events u
JOIN api_keys k ON k.id = u.api_key_id
WHERE k.tenant_id = $1 AND u.created_at >= $2`

// Candidate is a model that may answer the request.
type Candidate struct {
	PriceID   int64
	MaxInput  int // tokens
	MaxOutput int // tokens
}

// Reserve blocks the highest possible cost of a request. We do not know yet which
// candidate will answer, so the most expensive one counts. It returns
// ErrExceeded if the budget left is too small.
func (b *Budgets) Reserve(ctx context.Context, requestID string, tenantID int64, candidates []Candidate) (Reservation, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var prices []int64
	var inputs, outputs []int
	for _, c := range candidates {
		prices = append(prices, c.PriceID)
		inputs = append(inputs, c.MaxInput)
		outputs = append(outputs, c.MaxOutput)
	}

	var amount, limit int64
	err := b.pool.QueryRow(ctx, limitQuery, tenantID, prices, inputs, outputs).Scan(&amount, &limit)
	if errors.Is(err, pgx.ErrNoRows) {
		return Reservation{}, nil // no budget row = no limit
	}
	if err != nil {
		return Reservation{}, fmt.Errorf("cannot read budget: %w", err)
	}

	now := time.Now().UTC()
	counter := fmt.Sprintf("budget:%d:%s", tenantID, now.Format("2006-01"))
	res := Reservation{
		keys:   []string{counter, counter + ":open"},
		id:     fmt.Sprintf("%s:%d", requestID, amount),
		Amount: amount,
	}
	reserve := func() (int, error) {
		return reserveScript.Run(ctx, b.redis, res.keys, res.id, amount, limit,
			reservationTTL.Milliseconds(), counterTTL.Milliseconds()).Int()
	}

	result, err := reserve()
	if err == nil && result == -1 {
		// First request of the month, or Redis lost its data.
		monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
		if err := b.createCounter(ctx, res.keys, tenantID, monthStart); err != nil {
			return Reservation{}, err
		}
		result, err = reserve()
	}
	if err != nil {
		return Reservation{}, fmt.Errorf("cannot reserve budget: %w", err)
	}

	switch result {
	case 1:
		return res, nil
	case 0:
		return Reservation{}, ErrExceeded
	default:
		return Reservation{}, errors.New("budget counter disappeared")
	}
}

// createCounter starts the counter with what PostgreSQL says was spent. If
// several requests do this at once, only the first one has an effect.
func (b *Budgets) createCounter(ctx context.Context, keys []string, tenantID int64, monthStart time.Time) error {
	var spent int64
	if err := b.pool.QueryRow(ctx, spentQuery, tenantID, monthStart).Scan(&spent); err != nil {
		return fmt.Errorf("cannot read spending: %w", err)
	}
	err := createScript.Run(ctx, b.redis, keys, spent, counterTTL.Milliseconds()).Err()
	if err != nil && !errors.Is(err, redis.Nil) { // Nil = the script returns nothing
		return fmt.Errorf("cannot create budget counter: %w", err)
	}
	return nil
}

// Settle replaces a reservation with the real cost in nano-dollars. Call it
// after the usage is saved. It works even if ctx is already cancelled. If it
// fails, call it later with again = true.
func (b *Budgets) Settle(ctx context.Context, res Reservation, cost int64, again bool) error {
	if res.Empty() {
		return nil // no budget limit, so nothing was reserved
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()

	err := settleScript.Run(ctx, b.redis, res.keys, res.id, cost-res.Amount, cost, again).Err()
	if err != nil && !errors.Is(err, redis.Nil) {
		return fmt.Errorf("cannot settle budget: %w", err)
	}
	return nil
}
