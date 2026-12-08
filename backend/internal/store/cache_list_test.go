package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

func testAtomicList(t *testing.T, c Cache, expiry cacheExpiry) {
	t.Helper()
	ctx := context.Background()
	const ttl = 7 * 24 * time.Hour
	read := func() []map[string]json.RawMessage {
		t.Helper()
		raw, ok, err := c.Get(ctx, "notifications")
		if err != nil || !ok {
			t.Fatalf("get: %v %v", ok, err)
		}
		var list []map[string]json.RawMessage
		if err := json.Unmarshal(raw, &list); err != nil {
			t.Fatal(err)
		}
		return list
	}
	appendBatch := func(offset int) {
		t.Helper()
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range 40 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				value := []byte(fmt.Sprintf(`{"id":%d}`, offset+i))
				if err := c.PrependJSON(ctx, "notifications", value, 50, ttl); err != nil {
					t.Errorf("prepend: %v", err)
				}
			}()
		}
		close(start)
		wg.Wait()
	}
	legacy := `[{"id":-1,"future_field":9007199254740993,"nested":[],"title":"old"}]`
	if err := c.Set(ctx, "notifications", []byte(legacy), time.Second); err != nil {
		t.Fatal(err)
	}
	appendBatch(0)
	first := read()
	if len(first) != 41 {
		t.Fatalf("lost entries below limit: %d", len(first))
	}
	seen := map[string]bool{}
	for _, value := range first {
		id := string(value["id"])
		if seen[id] {
			t.Errorf("duplicate %s", id)
		}
		seen[id] = true
	}
	if string(first[40]["future_field"]) != "9007199254740993" || string(first[40]["nested"]) != "[]" {
		t.Fatalf("legacy data changed: %s", first[40])
	}
	remaining := time.Until(expiry("notifications"))
	if remaining < ttl-time.Minute || remaining > ttl {
		t.Errorf("refreshed TTL: %v", remaining)
	}
	original := expiry("notifications")
	time.Sleep(5 * time.Millisecond)
	appendBatch(40)
	second := read()
	if len(second) != 50 {
		t.Fatalf("bound: %d", len(second))
	}
	seen = map[string]bool{}
	for i, value := range second {
		var id int
		if err := json.Unmarshal(value["id"], &id); err != nil {
			t.Fatal(err)
		}
		if seen[string(value["id"])] {
			t.Errorf("duplicate %d", id)
		}
		seen[string(value["id"])] = true
		if i < 40 && (id < 40 || id >= 80) {
			t.Errorf("newest batch not first: %d", id)
		}
		if i >= 40 && string(value["id"]) != string(first[i-40]["id"]) {
			t.Error("older retained order changed")
		}
	}
	if !expiry("notifications").After(original) {
		t.Error("append did not refresh TTL")
	}
	if err := c.Set(ctx, "expired", []byte("invalid"), time.Millisecond); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	if err := c.PrependJSON(ctx, "expired", []byte(`{"id":1}`), 50, 0); err != nil {
		t.Fatal(err)
	}
	if !expiry("expired").IsZero() {
		t.Error("zero TTL list should be permanent")
	}
}

func testListErrors(t *testing.T, c Cache, expiry cacheExpiry) {
	t.Helper()
	ctx := context.Background()
	for _, raw := range []string{`[{"id":"existing"}]`, `not JSON`, `{}`, `1`} {
		if err := c.Set(ctx, "errors", []byte(raw), time.Minute); err != nil {
			t.Fatal(err)
		}
		original := expiry("errors")
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if err := c.PrependJSON(canceled, "errors", []byte(`{}`), 50, time.Hour); !errors.Is(err, context.Canceled) {
			t.Errorf("cancel: %v", err)
		}
		for _, value := range []string{`broken`, `{}`} {
			limit := 0
			if value == "broken" {
				limit = 50
			}
			if err := c.PrependJSON(ctx, "errors", []byte(value), limit, time.Hour); err == nil {
				t.Error("expected validation error")
			}
		}
		if raw != `[{"id":"existing"}]` {
			if err := c.PrependJSON(ctx, "errors", []byte(`{}`), 50, time.Hour); err == nil {
				t.Error("expected stored JSON error")
			}
		}
		got, ok, err := c.Get(ctx, "errors")
		if err != nil || !ok || string(got) != raw || !expiry("errors").Equal(original) {
			t.Fatalf("failed append modified data: %q %v %v", got, ok, err)
		}
	}
}

func TestMemoryCache_AtomicList(t *testing.T) {
	c := NewMemoryCache(time.Millisecond)
	defer c.Close()
	testAtomicList(t, c, memoryExpiry(c))
	testListErrors(t, c, memoryExpiry(c))
}
