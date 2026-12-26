// Package cache keeps complete answers, so that an identical request does not
// have to be paid twice.
package cache

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	ttl          = 10 * time.Minute
	redisTimeout = 500 * time.Millisecond

	// MaxBytes is the size of the largest answer we keep.
	MaxBytes = 1 << 20
)

// Answer is a complete answer, exactly as the client received it.
type Answer struct {
	ContentType string
	Body        []byte
}

// Cache stores answers in Redis.
type Cache struct {
	redis *redis.Client
}

func New(client *redis.Client) *Cache {
	return &Cache{redis: client}
}

// Key identifies a request. It contains the tenant, so a tenant can never
// receive the answer of another one.
func Key(tenantID int64, request []byte) string {
	return fmt.Sprintf("cache:%d:%x", tenantID, sha256.Sum256(request))
}

// Get returns a stored answer, or nil if there is none.
func (c *Cache) Get(ctx context.Context, key string) (*Answer, error) {
	ctx, cancel := context.WithTimeout(ctx, redisTimeout)
	defer cancel()

	data, err := c.redis.Get(ctx, key).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var a Answer
	if err := json.Unmarshal(data, &a); err != nil {
		return nil, err
	}
	return &a, nil
}

// Set stores an answer, even if ctx is already cancelled.
func (c *Cache) Set(ctx context.Context, key string, a *Answer) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), redisTimeout)
	defer cancel()

	data, err := json.Marshal(a)
	if err != nil {
		return err
	}
	return c.redis.Set(ctx, key, data, ttl).Err()
}
