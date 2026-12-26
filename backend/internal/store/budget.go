package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

var ErrDailyBudget = errors.New("daily LLM budget exhausted")

// DailyBudget shares the review database so quotas survive restarts and Redis outages.
// The zero value rejects new work when the configured database could not be opened.
type DailyBudget struct {
	db              *sql.DB
	perUser, global int64
	now             func() time.Time
}

func (s *SQLiteStore) DailyBudget(perUser, global int64) *DailyBudget {
	return &DailyBudget{s.db, perUser, global, time.Now}
}

func (s *PostgresStore) DailyBudget(perUser, global int64) *DailyBudget {
	return &DailyBudget{s.db, perUser, global, time.Now}
}

// Reserve charges both limits or neither. An empty subject charges only the global
// budget (webhooks). Anonymous requests share a single subject across all IPs.
func (b *DailyBudget) Reserve(ctx context.Context, subject string, calls int64) error {
	if b == nil { // Tests and callers without budget enforcement.
		return nil
	}
	if b.db == nil || calls <= 0 {
		return errors.New("daily LLM budget unavailable")
	}
	day := b.now().UTC().Format("2006-01-02")
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// One row per subject. A delayed request from yesterday cannot roll today's counter back.
	const charge = `INSERT INTO llm_budget (subject, day, used) VALUES ($1, $2, $3)
		ON CONFLICT(subject) DO UPDATE SET day = excluded.day,
		  used = CASE WHEN llm_budget.day < excluded.day THEN excluded.used
		              ELSE llm_budget.used + excluded.used END
		WHERE llm_budget.day < excluded.day
		   OR (llm_budget.day = excluded.day AND llm_budget.used <= $4)`
	for _, limit := range []struct {
		key string
		max int64
	}{{"global", b.global}, {subject, b.perUser}} {
		if limit.key == "" {
			continue
		}
		if calls > limit.max {
			return ErrDailyBudget
		}
		result, err := tx.ExecContext(ctx, charge, limit.key, day, calls, limit.max-calls)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrDailyBudget
		}
	}
	return tx.Commit()
}
