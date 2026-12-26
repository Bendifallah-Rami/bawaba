// Package ratelimit limits how many requests each API key can make.
package ratelimit

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/Bendifallah-Rami/bawaba/internal/auth"
)

const (
	window       = time.Minute
	redisTimeout = 500 * time.Millisecond // short, so a Redis problem does not slow every request
)

// countRequest adds 1 to the counter and returns the new count and the time
// left in the window. The first request starts the window.
//
// Redis runs a script as one step. With two separate commands, a crash between
// INCR and PEXPIRE would leave a counter that never resets.
var countRequest = redis.NewScript(`
local count = redis.call('INCR', KEYS[1])
if count == 1 then
    redis.call('PEXPIRE', KEYS[1], ARGV[1])
end
return {count, redis.call('PTTL', KEYS[1])}
`)

// Limit calls next only if the API key is under its limit. It must run after
// auth.RequireKey.
func Limit(client *redis.Client, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, ok := auth.KeyFrom(r.Context())
		if !ok {
			slog.Error("rate limit without an API key")
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		if key.LimitPerMinute == 0 { // no limit
			next.ServeHTTP(w, r)
			return
		}

		count, resetIn, err := increment(r.Context(), client, key.ID)
		if err != nil {
			if r.Context().Err() != nil {
				return // the client left, nobody is waiting for an answer
			}
			// Without Redis we let requests through: a missing rate limit for a
			// short time is better than stopping every client.
			slog.Error("cannot check rate limit, request allowed", "key_id", key.ID, "error", err)
			next.ServeHTTP(w, r)
			return
		}
		if count > int64(key.LimitPerMinute) {
			// Rounded up, so the client never comes back too early.
			seconds := int64((resetIn + time.Second - 1) / time.Second)
			w.Header().Set("Retry-After", strconv.FormatInt(seconds, 10))
			http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// increment records one request and returns the total in the current window.
func increment(ctx context.Context, client *redis.Client, keyID int64) (total int64, resetIn time.Duration, err error) {
	ctx, cancel := context.WithTimeout(ctx, redisTimeout)
	defer cancel()

	redisKey := fmt.Sprintf("ratelimit:%d", keyID)
	result, err := countRequest.Run(ctx, client, []string{redisKey}, window.Milliseconds()).Int64Slice()
	if err != nil {
		return 0, 0, err
	}
	return result[0], time.Duration(result[1]) * time.Millisecond, nil
}
