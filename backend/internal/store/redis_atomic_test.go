package store

import (
	"context"
	"testing"
	"time"
)

func redisExpiry(t *testing.T, c *RedisCache) cacheExpiry {
	t.Helper()
	return func(key string) time.Time {
		ms, err := c.client.Do(context.Background(), "PEXPIRETIME", key).Int64()
		if err != nil {
			t.Errorf("expiry: %v", err)
			return time.Time{}
		}
		if ms < 0 {
			return time.Time{}
		}
		return time.UnixMilli(ms)
	}
}

func TestRedisCache_AtomicCounter(t *testing.T) {
	c := redisTestCache(t)
	testAtomicCounter(t, c, redisExpiry(t, c))
}

func TestRedisCache_IncrErrorPreservesValue(t *testing.T) {
	c := redisTestCache(t)
	ctx := context.Background()
	const maximum = "9223372036854775807"
	if err := c.Set(ctx, "overflow", []byte(maximum), time.Minute); err != nil {
		t.Fatal(err)
	}
	expiry := redisExpiry(t, c)("overflow")
	if _, err := c.Incr(ctx, "overflow", time.Hour); err == nil {
		t.Fatal("expected overflow error")
	}
	got, ok, err := c.Get(ctx, "overflow")
	if err != nil || !ok || string(got) != maximum || !expiry.Equal(redisExpiry(t, c)("overflow")) {
		t.Fatalf("overflow changed state: %q %v %v", got, ok, err)
	}
}
