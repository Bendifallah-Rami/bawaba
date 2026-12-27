package database

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// ConnectRedis opens a connection pool and checks that Redis answers.
func ConnectRedis(ctx context.Context, url string) (*redis.Client, error) {
	options, err := redis.ParseURL(url)
	if err != nil {
		// The original error can contain the URL, and so the password.
		return nil, errors.New("REDIS_URL is not a valid Redis URL")
	}
	// By default the client ignores the deadline of ctx while it waits for an
	// answer, so a Redis that hangs would block every request for seconds.
	options.ContextTimeoutEnabled = true
	client := redis.NewClient(options)

	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	if err := client.Ping(pingCtx).Err(); err != nil {
		client.Close()
		return nil, fmt.Errorf("cannot reach Redis: %w", err)
	}
	return client, nil
}
