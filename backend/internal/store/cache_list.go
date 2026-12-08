package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// prependJSON preserves raw JSON elements, including unknown fields and large numbers.
func prependJSON(raw, value []byte, limit int) ([]byte, error) {
	if limit <= 0 {
		return nil, errors.New("cache: list limit must be positive")
	}
	if !json.Valid(value) {
		return nil, errors.New("cache: invalid JSON list element")
	}
	var existing []json.RawMessage
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &existing); err != nil {
			return nil, fmt.Errorf("cache: decode JSON list: %w", err)
		}
	}
	if len(existing) >= limit {
		existing = existing[:limit-1]
	}
	return json.Marshal(append([]json.RawMessage{value}, existing...))
}

// PrependJSON atomically prepends one element, bounds the list, and refreshes its TTL.
func (c *MemoryCache) PrependJSON(ctx context.Context, key string, value []byte, limit int, ttl time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	now := time.Now()
	var raw []byte
	if it, ok := c.items[key]; ok && (it.expiresAt.IsZero() || now.Before(it.expiresAt)) {
		if it.isCounter {
			return errors.New("cache: prepend on counter key")
		}
		raw = it.value
	}
	out, err := prependJSON(raw, value, limit)
	if err != nil {
		return err
	}
	it := &cacheItem{value: out}
	if ttl > 0 {
		it.expiresAt = now.Add(ttl)
	}
	c.items[key] = it
	return nil
}

// PrependJSON uses WATCH to preserve the existing JSON string format across instances.
func (c *RedisCache) PrependJSON(ctx context.Context, key string, value []byte, limit int, ttl time.Duration) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := c.client.Watch(ctx, func(tx *redis.Tx) error {
			raw, err := tx.Get(ctx, key).Bytes()
			if err != nil && !errors.Is(err, redis.Nil) {
				return err
			}
			out, err := prependJSON(raw, value, limit)
			if err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			_, err = tx.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
				pipe.Set(ctx, key, out, ttl)
				return nil
			})
			return err
		}, key)
		if !errors.Is(err, redis.TxFailedErr) {
			return err
		}
	}
}
