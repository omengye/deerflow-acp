package runtime

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

const windowTTL = 14 * 24 * time.Hour

func migrateWindowBounds(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS harness_window_bounds (
 route TEXT PRIMARY KEY, accepted INTEGER NOT NULL DEFAULT 0, accepted_at INTEGER NOT NULL DEFAULT 0,
 rejected INTEGER NOT NULL DEFAULT 0, rejected_at INTEGER NOT NULL DEFAULT 0)`)
	return err
}

func (s *Store) WindowBounds(ctx context.Context, key string) (int64, int64, error) {
	var accepted, rejected int64
	err := s.db.QueryRowContext(ctx, `SELECT CASE WHEN accepted_at>?2 THEN accepted ELSE 0 END,
 CASE WHEN rejected_at>?2 THEN rejected ELSE 0 END FROM harness_window_bounds WHERE route=?1`, key, time.Now().Add(-windowTTL).Unix()).Scan(&accepted, &rejected)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, nil
	}
	return accepted, rejected, err
}

// Each extreme expires independently. Routine small successes must not keep a
// past rejection alive indefinitely. A larger success disproves the old cap.
func (s *Store) ObserveWindow(ctx context.Context, key string, tokens int64, accepted bool) error {
	if len(key) != 64 || tokens <= 0 || tokens > 16_000_000 {
		return nil
	}
	now := time.Now().Unix()
	cutoff := now - int64(windowTTL/time.Second)
	q := `INSERT INTO harness_window_bounds(route,rejected,rejected_at) VALUES(?1,?2,?3)
 ON CONFLICT(route) DO UPDATE SET rejected=?2,rejected_at=?3,
 accepted=CASE WHEN accepted>=?2 THEN 0 ELSE accepted END
 WHERE rejected=0 OR rejected>?2 OR rejected_at<=?4`
	if accepted {
		q = `INSERT INTO harness_window_bounds(route,accepted,accepted_at) VALUES(?1,?2,?3)
 ON CONFLICT(route) DO UPDATE SET accepted=?2,accepted_at=?3,
 rejected=CASE WHEN rejected<=?2 THEN 0 ELSE rejected END
 WHERE accepted<?2 OR accepted_at<=?4 OR (rejected>0 AND rejected<=?2)`
	}
	_, err := s.db.ExecContext(ctx, q, key, tokens, now, cutoff)
	return err
}
