package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// RedisCache shares ephemeral state across instances using Redis.
type RedisCache struct {
	client *redis.Client
}

// NewRedisCache opens a Redis URL and checks connectivity before returning.
func NewRedisCache(url string) (*RedisCache, error) {
	opts, err := redis.ParseURL(url)
	if err != nil {
		return nil, fmt.Errorf("redis parse url: %w", err)
	}
	client := redis.NewClient(opts)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("redis ping: %w", err)
	}
	return &RedisCache{client: client}, nil
}

// Close closes the underlying connection pool.
func (c *RedisCache) Close() error { return c.client.Close() }

// Get treats redis.Nil as a miss and propagates other errors.
func (c *RedisCache) Get(ctx context.Context, key string) ([]byte, bool, error) {
	v, err := c.client.Get(ctx, key).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return v, true, nil
}

// Set writes a value and TTL; ttl=0 keeps it until deletion.
func (c *RedisCache) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	return c.client.Set(ctx, key, value, ttl).Err()
}

// incrScript creates the counter with its TTL before any increment can be observed.
var incrScript = redis.NewScript(`
if redis.call('EXISTS', KEYS[1]) == 0 then
    if tonumber(ARGV[1]) > 0 then
        redis.call('SET', KEYS[1], '1', 'PX', ARGV[1])
    else
        redis.call('SET', KEYS[1], '1')
    end
    return 1
end
redis.call('INCR', KEYS[1])
return redis.call('GET', KEYS[1])
`)

// Incr preserves the original expiry on every increment after creation.
func (c *RedisCache) Incr(ctx context.Context, key string, ttl time.Duration) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	milliseconds := ttl.Milliseconds()
	if ttl > 0 && milliseconds == 0 {
		milliseconds = 1
	}
	return incrScript.Run(ctx, c.client, []string{key}, milliseconds).Int64()
}

// Delete removes a key, ignoring missing keys.
func (c *RedisCache) Delete(ctx context.Context, key string) error {
	return c.client.Del(ctx, key).Err()
}

// Ping checks connectivity for the readiness handler.
func (c *RedisCache) Ping(ctx context.Context) error {
	return c.client.Ping(ctx).Err()
}

// RedisCache implements Cache.
var _ Cache = (*RedisCache)(nil)
