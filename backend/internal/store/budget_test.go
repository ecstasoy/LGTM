package store

import (
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSQLiteDailyBudget(t *testing.T) {
	s := newTestStore(t)
	checkDailyBudget(t, s.DailyBudget(5, 12))
}

func TestPostgresDailyBudget(t *testing.T) {
	s := postgresTestStore(t)
	if _, err := s.db.Exec("TRUNCATE TABLE llm_budget"); err != nil {
		t.Fatal(err)
	}
	checkDailyBudget(t, s.DailyBudget(5, 12))
}

func checkDailyBudget(t *testing.T, b *DailyBudget) {
	now := time.Date(2026, 12, 30, 18, 59, 0, 0, time.FixedZone("EST", -5*3600))
	b.now = func() time.Time { return now }
	charge := func(user string, calls int64, want error) {
		t.Helper()
		if err := b.Reserve(t.Context(), user, calls); !errors.Is(err, want) {
			t.Fatalf("Reserve(%q,%d) = %v, want %v", user, calls, err, want)
		}
	}
	charge("alice", 6, ErrDailyBudget)
	charge("alice", 5, nil)
	charge("alice", 1, ErrDailyBudget)
	charge("bob", 5, nil) // Alice's rejected attempts must not use the global allowance.
	charge("", 2, nil)
	charge("carol", 1, ErrDailyBudget)
	now = now.Add(time.Minute)
	charge("alice", 5, nil) // midnight UTC
	now = now.Add(-time.Minute)
	charge("", 1, ErrDailyBudget)
	now = now.Add(25 * time.Hour)

	var allowed atomic.Int32
	var wg sync.WaitGroup
	for range 25 {
		wg.Go(func() {
			err := b.Reserve(t.Context(), "shared", 1)
			if err == nil {
				allowed.Add(1)
			} else if !errors.Is(err, ErrDailyBudget) {
				t.Errorf("concurrent reserve: %v", err)
			}
		})
	}
	wg.Wait()
	if allowed.Load() != 5 {
		t.Fatalf("concurrent calls admitted = %d, want 5", allowed.Load())
	}
	charge("", 7, nil)
	charge("", 1, ErrDailyBudget)
}

func TestSQLiteDailyBudgetSurvivesReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reviews.db")
	for i := range 2 {
		s, err := NewSQLiteStore(path)
		if err != nil {
			t.Fatal(err)
		}
		b := s.DailyBudget(1, 2)
		b.now = func() time.Time { return time.Unix(1700000000, 0) }
		err = b.Reserve(t.Context(), "anon", 1)
		s.Close()
		if (i == 0 && err != nil) || (i == 1 && !errors.Is(err, ErrDailyBudget)) {
			t.Fatalf("open %d: %v", i, err)
		}
	}
}
