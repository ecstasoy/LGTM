package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

type cacheExpiry func(string) time.Time

func memoryExpiry(c *MemoryCache) cacheExpiry {
	return func(key string) time.Time {
		c.mu.Lock()
		defer c.mu.Unlock()
		if it := c.items[key]; it != nil {
			return it.expiresAt
		}
		return time.Time{}
	}
}

func testAtomicCounter(t *testing.T, c Cache, expiry cacheExpiry) {
	t.Helper()
	ctx := context.Background()
	const workers = 64
	results := make(chan int64, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			n, err := c.Incr(ctx, "claim", 2*time.Second)
			if err != nil {
				t.Errorf("incr: %v", err)
				return
			}
			if expiry("claim").IsZero() {
				t.Error("observed counter without expiry")
			}
			results <- n
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	seen := map[int64]bool{}
	for n := range results {
		if seen[n] {
			t.Errorf("duplicate count %d", n)
		}
		seen[n] = true
	}
	for n := int64(1); n <= workers; n++ {
		if !seen[n] {
			t.Errorf("missing count %d", n)
		}
	}
	original := expiry("claim")
	if n, err := c.Incr(ctx, "claim", time.Hour); err != nil || n != workers+1 {
		t.Fatalf("repeat: %d, %v", n, err)
	}
	if got := expiry("claim"); !got.Equal(original) {
		t.Fatalf("expiry extended: %v -> %v", original, got)
	}
	time.Sleep(time.Until(original) + 20*time.Millisecond)
	if n, err := c.Incr(ctx, "claim", 500*time.Millisecond); err != nil || n != 1 {
		t.Fatalf("reacquire: %d, %v", n, err)
	}
	remaining := time.Until(expiry("claim"))
	if remaining <= 0 || remaining > 500*time.Millisecond {
		t.Errorf("subsecond TTL: %v", remaining)
	}
	for i := int64(1); i <= 3; i++ {
		if n, err := c.Incr(ctx, "permanent", 0); err != nil || n != i {
			t.Fatalf("permanent: %d, %v", n, err)
		}
	}
	if _, err := c.Incr(ctx, "permanent", time.Hour); err != nil {
		t.Fatal(err)
	}
	if !expiry("permanent").IsZero() {
		t.Error("existing permanent counter acquired a TTL")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := c.Incr(canceled, "canceled", time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
	if _, ok, err := c.Get(ctx, "canceled"); err != nil || ok {
		t.Fatalf("canceled mutation: %v, %v", ok, err)
	}
	if err := c.Set(ctx, "invalid", []byte("not a counter"), time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Incr(ctx, "invalid", time.Hour); err == nil {
		t.Error("expected non-counter error")
	}
}

func TestMemoryCache_AtomicCounter(t *testing.T) {
	c := NewMemoryCache(time.Millisecond)
	defer c.Close()
	testAtomicCounter(t, c, memoryExpiry(c))
}

func TestMemoryCache_ConcurrentExpiryReplacement(t *testing.T) {
	c := NewMemoryCache(time.Microsecond)
	defer c.Close()
	ctx := context.Background()
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			key := fmt.Sprintf("replacement-%d", i)
			for range 200 {
				if err := c.Set(ctx, key, []byte("expired"), time.Nanosecond); err != nil {
					t.Error(err)
				}
				done := make(chan struct{})
				go func() { c.Get(ctx, key); c.sweep(time.Now()); close(done) }()
				if err := c.Set(ctx, key, []byte("replacement"), 0); err != nil {
					t.Error(err)
				}
				<-done
				if got, ok, err := c.Get(ctx, key); err != nil || !ok || string(got) != "replacement" {
					t.Errorf("replacement lost: %q %v %v", got, ok, err)
				}
			}
		}()
	}
	wg.Wait()
}
