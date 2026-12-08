package store

import (
	"context"
	"errors"
	"math"
	"sync"
	"time"
)

// Cache holds ephemeral values, counters, and expiring shared state.
type Cache interface {
	// Get returns ok=false for missing or expired values and an error for backend failures.
	Get(ctx context.Context, key string) (value []byte, ok bool, err error)
	// Set writes a value with a TTL; ttl=0 keeps it until deletion.
	Set(ctx context.Context, key string, value []byte, ttl time.Duration) error
	// Incr atomically increments from zero and sets a positive TTL only on creation.
	Incr(ctx context.Context, key string, ttl time.Duration) (int64, error)
	// PrependJSON atomically prepends a JSON element, retains at most limit entries, and refreshes TTL.
	PrependJSON(ctx context.Context, key string, value []byte, limit int, ttl time.Duration) error
	// Delete removes a key immediately.
	Delete(ctx context.Context, key string) error
}

// ErrCacheClosed indicates an unavailable cache.
var ErrCacheClosed = errors.New("cache: closed")

// ErrIncrOnNonCounter is returned when Incr is called on a key that was written via Set.
var ErrIncrOnNonCounter = errors.New("cache: Incr called on non-counter key")

// MemoryCache serializes mutations and expiry cleanup under one lock.
type MemoryCache struct {
	items         map[string]*cacheItem
	sweepInterval time.Duration
	stopOnce      sync.Once
	stop          chan struct{}
	mu            sync.Mutex
}

type cacheItem struct {
	value     []byte
	intValue  int64
	isCounter bool
	expiresAt time.Time // Zero means no expiry.
}

// NewMemoryCache starts a cache with a default sweep interval of one minute.
func NewMemoryCache(sweepInterval time.Duration) *MemoryCache {
	if sweepInterval <= 0 {
		sweepInterval = time.Minute
	}
	c := &MemoryCache{
		items:         make(map[string]*cacheItem),
		sweepInterval: sweepInterval,
		stop:          make(chan struct{}),
	}
	go c.sweepLoop()
	return c
}

// Close stops background cleanup and is safe to call repeatedly.
func (c *MemoryCache) Close() error {
	c.stopOnce.Do(func() { close(c.stop) })
	return nil
}

func (c *MemoryCache) Get(ctx context.Context, key string) ([]byte, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	it, ok := c.items[key]
	if !ok {
		return nil, false, nil
	}
	if !it.expiresAt.IsZero() && time.Now().After(it.expiresAt) {
		delete(c.items, key)
		return nil, false, nil
	}
	cp := make([]byte, len(it.value))
	copy(cp, it.value)
	return cp, true, nil
}

func (c *MemoryCache) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	cp := make([]byte, len(value))
	copy(cp, value)
	it := &cacheItem{value: cp}
	if ttl > 0 {
		it.expiresAt = time.Now().Add(ttl)
	}
	c.items[key] = it
	return nil
}

func (c *MemoryCache) Incr(ctx context.Context, key string, ttl time.Duration) (int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	now := time.Now()
	if it, ok := c.items[key]; ok {
		if it.expiresAt.IsZero() || now.Before(it.expiresAt) {
			if !it.isCounter {
				return 0, ErrIncrOnNonCounter
			}
			if it.intValue == math.MaxInt64 {
				return 0, errors.New("cache: counter overflow")
			}
			it.intValue++
			it.isCounter = true
			c.items[key] = it
			return it.intValue, nil
		}
		// Expired entries are replaced.
	}
	it := &cacheItem{intValue: 1, isCounter: true}
	if ttl > 0 {
		it.expiresAt = now.Add(ttl)
	}
	c.items[key] = it
	return 1, nil
}

func (c *MemoryCache) Delete(ctx context.Context, key string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	delete(c.items, key)
	return nil
}

// sweepLoop periodically removes expired entries under the mutation lock.
func (c *MemoryCache) sweepLoop() {
	ticker := time.NewTicker(c.sweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-c.stop:
			return
		case now := <-ticker.C:
			c.sweep(now)
		}
	}
}

func (c *MemoryCache) sweep(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, it := range c.items {
		if !it.expiresAt.IsZero() && !now.Before(it.expiresAt) {
			delete(c.items, key)
		}
	}
}
