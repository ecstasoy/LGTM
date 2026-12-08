package store

import (
	"context"
	"errors"
	"github.com/redis/go-redis/v9"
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

func TestRedisCache_AtomicList(t *testing.T) {
	c := redisTestCache(t)
	testAtomicList(t, c, redisExpiry(t, c))
	testListErrors(t, c, redisExpiry(t, c))
}

// readFailureHook injects a failed read without changing stored Redis data.
type readFailureHook struct {
	err       error
	afterRead func()
}

func (h *readFailureHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *readFailureHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (h *readFailureHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if cmd.Name() == "get" && h.err != nil {
			return h.err
		}
		err := next(ctx, cmd)
		if cmd.Name() == "get" && h.afterRead != nil {
			h.afterRead()
		}
		return err
	}
}

func TestRedisCache_ListReadFailurePreservesData(t *testing.T) {
	c := redisTestCache(t)
	ctx := context.Background()
	raw := []byte(`[{"id":"existing"}]`)
	if err := c.Set(ctx, "notifications", raw, time.Minute); err != nil {
		t.Fatal(err)
	}
	original := redisExpiry(t, c)("notifications")
	expected := errors.New("injected read failure")
	hook := &readFailureHook{err: expected}
	c.client.AddHook(hook)
	if err := c.PrependJSON(ctx, "notifications", []byte(`{}`), 50, time.Hour); !errors.Is(err, expected) {
		t.Fatalf("read error: %v", err)
	}
	hook.err = nil
	got, ok, err := c.Get(ctx, "notifications")
	if err != nil || !ok || string(got) != string(raw) || !original.Equal(redisExpiry(t, c)("notifications")) {
		t.Fatalf("failed read overwrote data: %q %v %v", got, ok, err)
	}
}

func TestRedisCache_IncrLargeInteger(t *testing.T) {
	c := redisTestCache(t)
	ctx := context.Background()
	if err := c.Set(ctx, "large", []byte("9007199254740992"), 0); err != nil {
		t.Fatal(err)
	}
	if n, err := c.Incr(ctx, "large", time.Minute); err != nil || n != 9007199254740993 {
		t.Fatalf("integer precision: %d %v", n, err)
	}
}

func TestRedisCache_ListCanceledAfterRead(t *testing.T) {
	c := redisTestCache(t)
	ctx := context.Background()
	raw := []byte(`[{"id":"existing"}]`)
	if err := c.Set(ctx, "notifications", raw, time.Minute); err != nil {
		t.Fatal(err)
	}
	original := redisExpiry(t, c)("notifications")
	canceled, cancel := context.WithCancel(ctx)
	defer cancel()
	c.client.AddHook(&readFailureHook{afterRead: cancel})
	if err := c.PrependJSON(canceled, "notifications", []byte(`{}`), 50, time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel after read: %v", err)
	}
	got, ok, err := c.Get(ctx, "notifications")
	if err != nil || !ok || string(got) != string(raw) || !original.Equal(redisExpiry(t, c)("notifications")) {
		t.Fatalf("canceled append overwrote data: %q %v %v", got, ok, err)
	}
}
