package runtime

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

// Store only a digest of both histories at the import boundary. The event ID
// alone cannot detect a replacement in the middle of either history. Include
// the original run inventory, so even a failed post-import admission prevents
// the reversal. Data is read in stable primary-key order and never logged.
func importDigestTx(ctx context.Context, tx *sql.Tx, id string, b EngineBinding) (string, error) {
	hash := sha256.New()
	encode := json.NewEncoder(hash)
	native := []any{b.AppName, b.UserID, b.NativeSessionID}
	for _, q := range []struct {
		sql    string
		params []any
	}{
		{`SELECT * FROM sessions WHERE app_name=? AND user_id=? AND id=?`, native},
		{`SELECT * FROM events WHERE app_name=? AND user_id=? AND session_id=? ORDER BY timestamp,id`, native},
		{`SELECT seq,event_id,kind,payload FROM eino_session_events WHERE session_id=? ORDER BY seq`, []any{id}},
		{`SELECT sequence,run_id,event FROM harness_events WHERE session_id=? ORDER BY sequence`, []any{id}},
		{`SELECT * FROM harness_conversation_turns WHERE session_id=? ORDER BY event_id`, []any{id}},
		{`SELECT * FROM harness_conversation_hidden_events WHERE session_id=? ORDER BY first_sequence,last_sequence`, []any{id}},
		{`SELECT id,status,input_id FROM harness_runs WHERE session_id=? ORDER BY id`, []any{id}},
	} {
		rows, err := tx.QueryContext(ctx, q.sql, q.params...)
		if err != nil {
			return "", err
		}
		cols, err := rows.Columns()
		if err == nil {
			err = encode.Encode(cols)
		}
		values := make([]any, len(cols))
		dest := make([]any, len(cols))
		for i := range values {
			dest[i] = &values[i]
		}
		for err == nil && rows.Next() {
			if err = rows.Scan(dest...); err == nil {
				err = encode.Encode(values)
			}
		}
		if err = errors.Join(err, rows.Err(), rows.Close()); err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("%x", hash.Sum(nil)), nil
}

// RollbackConversationImport reactivates exactly the pre-import Eino owner.
// No old executable is involved. Keep the native generation and the migration
// receipt for inspection and scoped deletion. Never translate or replay input.
func (s *Service) RollbackConversationImport(ctx context.Context, owner, id, expectedHeadEventID string) error {
	if id == "" || expectedHeadEventID == "" {
		return harness.ErrInvalidInput
	}
	ctx, release, err := s.Coordinator.Begin(ctx, id, owner)
	if err != nil {
		return err
	}
	defer release()
	if err = s.Store.requireForegroundSession(ctx, id); err != nil {
		return err
	}
	tx, err := s.Store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	current, err := SessionEngineTx(ctx, tx, id)
	if err != nil {
		return err
	}
	var generation int64
	var head, digest string
	var reverted bool
	err = tx.QueryRowContext(ctx, `SELECT generation,native_head,snapshot_digest,reverted FROM harness_adk_imports WHERE session_id=? ORDER BY generation DESC LIMIT 1`, id).Scan(&generation, &head, &digest, &reverted)
	if errors.Is(err, sql.ErrNoRows) {
		return harness.ErrExecutionConflict
	}
	if err != nil {
		return err
	}
	if expectedHeadEventID != fmt.Sprintf("adk/%d/%s", generation, head) {
		return harness.ErrExecutionConflict
	}
	if reverted && current.Engine == EngineEino {
		return nil
	}
	if reverted || current.Engine != EngineADK || current.Generation != generation {
		return harness.ErrExecutionConflict
	}
	if err = conversationSafeTx(ctx, tx, id); err != nil {
		return err
	}
	tables, err := sessionTables(ctx, tx)
	if err != nil {
		return err
	}
	if err = checkArchiveExecutionTx(ctx, tx, id, tables); err != nil {
		return err
	}
	if err = verifyImportTx(ctx, tx, id, current, digest); err != nil {
		return err
	}
	// Rebind each public turn to its original, still immutable Eino cursor.
	// The NOT NULL constraint rejects any missing source boundary atomically.
	if _, err = tx.ExecContext(ctx, `UPDATE harness_conversation_turns AS t SET native_sequence=(
        SELECT e.seq FROM eino_session_events e WHERE e.session_id=t.session_id AND e.event_id=t.event_id)
        WHERE t.session_id=? AND t.active=1`, id); err != nil {
		return err
	}
	for _, q := range []struct {
		statement string
		gen       int64
	}{
		{`UPDATE harness_session_engines SET active=0 WHERE session_id=? AND generation=? AND active=1`, generation},
		{`UPDATE harness_session_engines SET active=1 WHERE session_id=? AND generation=? AND active=0 AND engine='eino'`, 1},
		{`UPDATE harness_adk_imports SET reverted=1 WHERE session_id=? AND generation=? AND reverted=0`, generation},
	} {
		result, err := tx.ExecContext(ctx, q.statement, id, q.gen)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return harness.ErrExecutionConflict
		}
	}
	if _, err = SessionEngineTx(ctx, tx, id); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.clearDecisions(owner, id)
	return nil
}

// Both idempotent imports and rollbacks must point to the same accepted run
// snapshot. Missing or displaced bindings are not permission to take it over.
func verifyImportTx(ctx context.Context, tx *sql.Tx, id string, current EngineBinding, digest string) error {
	var consistent bool
	err := tx.QueryRowContext(ctx, `SELECT
		NOT EXISTS(SELECT 1 FROM harness_approvals WHERE session_id=?1 AND decision='pending')
		AND NOT EXISTS(SELECT 1 FROM harness_runs h LEFT JOIN harness_run_engines r ON h.id=r.run_id
			WHERE h.session_id=?1 AND (r.run_id IS NULL OR r.session_id<>h.session_id OR r.generation<>1))
		AND NOT EXISTS(SELECT 1 FROM harness_run_engines WHERE session_id=?1 AND generation<>1)
		AND EXISTS(SELECT 1 FROM harness_session_engines WHERE session_id=?1 AND generation=1 AND engine='eino' AND active=0)
		AND EXISTS(SELECT 1 FROM harness_adk_imports m WHERE m.session_id=?1 AND m.generation=?2 AND reverted=0
			AND m.source_head=COALESCE((SELECT event_id FROM eino_session_events WHERE session_id=?1 ORDER BY seq DESC LIMIT 1),'')
			AND m.native_count=(SELECT COUNT(*) FROM events WHERE app_name=?3 AND user_id=?4 AND session_id=?5)
			AND m.native_head=COALESCE((SELECT id FROM events WHERE app_name=?3 AND user_id=?4 AND session_id=?5 ORDER BY timestamp DESC,id DESC LIMIT 1),''))`,
		id, current.Generation, current.AppName, current.UserID, current.NativeSessionID).Scan(&consistent)
	if err != nil {
		return err
	}
	if !consistent || digest == "" {
		return harness.ErrExecutionConflict
	}
	actual, err := importDigestTx(ctx, tx, id, current)
	if err != nil {
		return err
	}
	if actual != digest {
		return harness.ErrExecutionConflict
	}
	return nil
}
