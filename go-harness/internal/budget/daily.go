package budget

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"time"
)

const (
	DailyBucketBotAll        = "bot_all"
	DailyBucketProactiveAuto = "proactive_auto"
)

// DailyLimits bounds aggregate token and model-call spend per local calendar day.
// Zero values disable the corresponding cap (unlimited by default).
type DailyLimits struct {
	MaxTokens     int64 `json:"maxTokens,omitempty"`
	MaxModelCalls int   `json:"maxModelCalls,omitempty"`
}

// DailySnapshot is the durable spend recorded for one (day, bucket) pair.
type DailySnapshot struct {
	Day         string `json:"day"`
	Bucket      string `json:"bucket"`
	SpentTokens int64  `json:"spentTokens"`
	ModelCalls  int    `json:"modelCalls"`
	UpdatedAt   string `json:"updatedAt,omitempty"`
}

func migrateDailyUsage(db *sql.DB) error {
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS budget_daily_usage(
 day TEXT NOT NULL,
 bucket TEXT NOT NULL,
 spent_tokens INTEGER NOT NULL DEFAULT 0,
 model_calls INTEGER NOT NULL DEFAULT 0,
 updated_at TEXT NOT NULL,
 PRIMARY KEY(day, bucket)
);`)
	return err
}

// DayKey formats t into the local calendar day key (YYYY-MM-DD).
func DayKey(t time.Time) string {
	return t.Local().Format(time.DateOnly)
}

func (l *Ledger) dayNow() string {
	return DayKey(l.config.Now())
}

// RecordDailyUsageTx atomically accumulates token and model-call counts inside
// the caller's transaction. Negative deltas are ignored.
func (l *Ledger) RecordDailyUsageTx(ctx context.Context, tx *sql.Tx, day, bucket string, tokens int64, calls int) error {
	if bucket == "" {
		return ErrScope
	}
	if day == "" {
		day = l.dayNow()
	}
	if tokens < 0 {
		tokens = 0
	}
	if calls < 0 {
		calls = 0
	}
	if tokens == 0 && calls == 0 {
		return nil
	}
	now := l.config.Now().UTC().Format(time.RFC3339Nano)
	_, err := tx.ExecContext(ctx, `INSERT INTO budget_daily_usage(day,bucket,spent_tokens,model_calls,updated_at)
 VALUES(?,?,?,?,?)
 ON CONFLICT(day,bucket) DO UPDATE SET
 spent_tokens=budget_daily_usage.spent_tokens+excluded.spent_tokens,
 model_calls=budget_daily_usage.model_calls+excluded.model_calls,
 updated_at=excluded.updated_at`, day, bucket, tokens, calls, now)
	return err
}

// RecordStandaloneDailyUsage records usage for auxiliary/proactive model calls
// that do not hold a task-tree budget reservation.
func (l *Ledger) RecordStandaloneDailyUsage(ctx context.Context, day, bucket string, tokens int64, calls int) error {
	return l.transaction(ctx, "record daily usage", func(tx *sql.Tx) error {
		return l.RecordDailyUsageTx(ctx, tx, day, bucket, tokens, calls)
	})
}

func readDailyUsageTx(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, day, bucket string) (DailySnapshot, error) {
	snap := DailySnapshot{Day: day, Bucket: bucket}
	err := q.QueryRowContext(ctx, `SELECT spent_tokens,model_calls,updated_at FROM budget_daily_usage WHERE day=? AND bucket=?`, day, bucket).
		Scan(&snap.SpentTokens, &snap.ModelCalls, &snap.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return snap, nil
	}
	return snap, err
}

// DailyUsage returns the recorded usage for (day, bucket).
func (l *Ledger) DailyUsage(ctx context.Context, day, bucket string) (DailySnapshot, error) {
	if bucket == "" {
		return DailySnapshot{}, ErrScope
	}
	if day == "" {
		day = l.dayNow()
	}
	snap, err := readDailyUsageTx(ctx, l.db, day, bucket)
	return snap, persist("read daily usage", err)
}

// AllowDailyTx checks whether an additional call with estimatedTokens fits
// within limits for (day, bucket). Zero limits always allow.
func (l *Ledger) AllowDailyTx(ctx context.Context, tx *sql.Tx, day, bucket string, limits DailyLimits, estimatedTokens int64) (bool, DailySnapshot, error) {
	if bucket == "" {
		return false, DailySnapshot{}, ErrScope
	}
	if day == "" {
		day = l.dayNow()
	}
	if estimatedTokens < 0 {
		estimatedTokens = 0
	}
	snap, err := readDailyUsageTx(ctx, tx, day, bucket)
	if err != nil {
		return false, snap, err
	}
	return dailyAllows(snap, limits, estimatedTokens), snap, nil
}

// AllowDaily checks whether an additional call with estimatedTokens fits within
// limits for (day, bucket). Zero limits always allow.
func (l *Ledger) AllowDaily(ctx context.Context, day, bucket string, limits DailyLimits, estimatedTokens int64) (bool, DailySnapshot, error) {
	if bucket == "" {
		return false, DailySnapshot{}, ErrScope
	}
	if day == "" {
		day = l.dayNow()
	}
	if estimatedTokens < 0 {
		estimatedTokens = 0
	}
	snap, err := readDailyUsageTx(ctx, l.db, day, bucket)
	if err != nil {
		return false, snap, persist("allow daily", err)
	}
	return dailyAllows(snap, limits, estimatedTokens), snap, nil
}

func dailyAllows(snap DailySnapshot, limits DailyLimits, estimatedTokens int64) bool {
	if limits.MaxModelCalls > 0 && snap.ModelCalls >= limits.MaxModelCalls {
		return false
	}
	if limits.MaxTokens > 0 {
		if snap.SpentTokens >= limits.MaxTokens {
			return false
		}
		if estimatedTokens > math.MaxInt64-snap.SpentTokens || snap.SpentTokens+estimatedTokens > limits.MaxTokens {
			return false
		}
	}
	return true
}
