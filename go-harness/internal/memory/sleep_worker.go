package memory

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

// Coalesce completed, budgeted extraction jobs into one idle pass per scope.
// No new provider dispatch, no copy of the originating user text.
func (s *Store) ScheduleSleep(ctx context.Context, jobID string, now time.Time) error {
	return transact(ctx, s.db, func(tx *sql.Tx) error {
		j, status, err := storedJob(ctx, tx, jobID)
		if err != nil || status != "completed" || j.Result == "" {
			return err
		}
		if err = hydrateJob(ctx, tx, &j); err != nil {
			return err
		}
		if err = jobSourceReadyTx(ctx, tx, j); err != nil {
			return err
		}
		for _, kind := range []ScopeKind{GlobalScope, WorkspaceScope} {
			if _, ok := j.Versions[string(kind)]; !ok {
				continue
			}
			scope, err := j.scope(kind)
			if err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO memory_sleep_work(scope_key,job_id,kind,state,ready_at) VALUES(?,?,?,'queued',?)
 ON CONFLICT(scope_key) DO UPDATE SET job_id=excluded.job_id,kind=excluded.kind,
 state='queued',preview=NULL,attempts=0,ready_at=excluded.ready_at
 WHERE memory_sleep_work.job_id<>excluded.job_id`, scope.key, j.ID, kind, now.Add(time.Minute).Unix())
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// Preview and publication happen on different ticks. Both recheck the
// original session, learning switch, root stop and deletion fences.
func (s *Store) SleepStep(ctx context.Context, now time.Time, archive bool) error {
	var key, jobID, state string
	var attempts int
	err := transact(ctx, s.db, func(tx *sql.Tx) error {
		var kind ScopeKind
		var data []byte
		err := tx.QueryRowContext(ctx, `SELECT scope_key,job_id,kind,state,preview,attempts
 FROM memory_sleep_work WHERE state IN ('queued','previewed') AND ready_at<=?
 ORDER BY ready_at,scope_key LIMIT 1`, now.Unix()).Scan(&key, &jobID, &kind, &state, &data, &attempts)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		set := func(next string, raw []byte, delay time.Duration) error {
			_, err := tx.ExecContext(ctx, `UPDATE memory_sleep_work SET state=?,preview=?,ready_at=?,attempts=0 WHERE scope_key=? AND job_id=?`, next, raw, now.Add(delay).Unix(), key, jobID)
			return err
		}
		j, status, err := storedJob(ctx, tx, jobID)
		if err != nil {
			return err
		}
		if status != "completed" || j.Result == "" {
			return set("discarded", nil, 0)
		}
		if err = hydrateJob(ctx, tx, &j); err != nil {
			return set("discarded", nil, 0)
		}
		scope, err := j.scope(kind)
		if err != nil || scope.key != key || j.Versions[string(kind)] == nil {
			return set("discarded", nil, 0)
		}
		enabled, err := sessionLearningEnabled(ctx, tx, j.SessionID)
		if err != nil {
			return err
		}
		if !enabled {
			return set("discarded", nil, 0)
		}
		if err = jobSourceReadyTx(ctx, tx, j); err != nil {
			if _, refused := sourceRefusal(err); refused {
				return set("discarded", nil, 0)
			}
			return err
		}
		var busy bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM harness_runs WHERE status IN ('running','resuming','waiting_input'))`).Scan(&busy); err != nil {
			return err
		}
		if busy {
			return set(state, data, 30*time.Second)
		}
		preview, err := s.sleepPreviewTx(ctx, tx, scope, now)
		if err != nil {
			return err
		}
		if state == "queued" {
			raw, err := json.Marshal(preview)
			if err != nil {
				return err
			}
			if !archive || len(preview.Candidates) == 0 {
				return set("review", raw, 0)
			}
			return set("previewed", raw, time.Minute)
		}
		if !archive {
			return set("review", data, 0)
		}
		var saved harness.MemorySleepPreview
		if json.Unmarshal(data, &saved) != nil || preview.ScopeRevision != saved.ScopeRevision {
			return set("stale", nil, 0)
		}
		version := saved.ScopeRevision
		for _, item := range preview.Candidates {
			if item.Reason != "duplicate" && item.Reason != "expired" {
				continue
			}
			found := false
			for _, candidate := range saved.Candidates {
				if candidate == item {
					found = true
					break
				}
			}
			if !found {
				continue
			}
			if err := archiveSleepTx(ctx, tx, scope, version, item, jobID, "memory-sleep"); err != nil {
				return err
			}
			version++
		}
		return set("completed", data, 0)
	})
	if err != nil && key != "" && ctx.Err() == nil {
		// Rollback all fact changes before backing off the same job and state.
		_, backoff := s.db.ExecContext(ctx, `UPDATE memory_sleep_work SET attempts=attempts+1,
 state=CASE WHEN attempts>=2 THEN 'failed' ELSE state END,ready_at=?
 WHERE scope_key=? AND job_id=? AND state=? AND attempts=?`, now.Add(time.Minute<<min(attempts, 3)).Unix(), key, jobID, state, attempts)
		return errors.Join(err, backoff)
	}
	return err
}
