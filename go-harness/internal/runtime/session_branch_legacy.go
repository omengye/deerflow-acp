package runtime

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
)

func captureLegacyTurnTx(ctx context.Context, tx *sql.Tx, sessionID, runID string) error {
	var seq int64
	var payload []byte
	err := tx.QueryRowContext(ctx, `SELECT seq,payload FROM eino_session_events WHERE session_id=? ORDER BY seq DESC LIMIT 1`, sessionID).Scan(&seq, &payload)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	event, err := sqlite.DecodeSessionEvent(payload)
	if err != nil {
		return err
	}
	if !completedNativeTurn(event) {
		return nil
	}
	// An upgraded conversation can finish a new run before the first UI
	// boundary query. Recover all verifiable legacy turns before inserting the
	// latest one, otherwise that single row would suppress future backfill.
	// Ambiguous old history must not prevent an otherwise successful run from
	// finishing, and no partial backfill may leak into its transaction.
	if _, err = tx.ExecContext(ctx, `SAVEPOINT capture_conversation_backfill`); err != nil {
		return err
	}
	if backfillErr := backfillConversationTx(ctx, tx, sessionID); backfillErr != nil {
		if _, err = tx.ExecContext(ctx, `ROLLBACK TO capture_conversation_backfill`); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, `RELEASE capture_conversation_backfill`); err != nil {
		return err
	}
	return recordConversationTurnTx(ctx, tx, sessionID, runID, event.EventID, event.TurnID, seq)
}

func completedNativeTurn(event *adk.SessionEvent[*schema.Message]) bool {
	return event != nil && event.Kind == adk.SessionEventSessionStatusIdle && event.TurnID != "" && event.Lifecycle != nil && event.Lifecycle.State == adk.SessionRunStateIdle && event.Lifecycle.StopReason != nil && event.Lifecycle.StopReason.Type == adk.StopReasonEndTurn
}

// Legacy histories are admitted only when every native completed turn maps
// unambiguously to one completed foreground input. No timestamp guessing.
func backfillLegacyConversationTx(ctx context.Context, tx *sql.Tx, id string) error {
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM harness_conversation_turns WHERE session_id=?`, id).Scan(&count); err != nil || count != 0 {
		return err
	}
	var operations int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM harness_conversation_operations WHERE session_id=?`, id).Scan(&operations); err != nil || operations != 0 {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT seq,payload FROM eino_session_events WHERE session_id=? ORDER BY seq`, id)
	if err != nil {
		return err
	}
	var native []ConversationTurn
	legacy := false
	for rows.Next() {
		var seq int64
		var payload []byte
		if err = rows.Scan(&seq, &payload); err != nil {
			break
		}
		event, e := sqlite.DecodeSessionEvent(payload)
		if e != nil {
			err = e
			break
		}
		if event.Kind == adk.SessionEventRollback {
			legacy = true
		}
		if completedNativeTurn(event) {
			native = append(native, ConversationTurn{TurnID: event.TurnID, EventID: event.EventID, nativeSequence: seq})
		}
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return err
	}
	if len(native) == 0 {
		return nil
	}
	rows, err = tx.QueryContext(ctx, `SELECT r.id,r.status,MIN(e.sequence),(SELECT MAX(h.sequence) FROM harness_events h WHERE h.run_id=r.id AND h.session_id=r.session_id) FROM harness_runs r JOIN harness_events e ON e.run_id=r.id AND e.session_id=r.session_id WHERE r.session_id=? GROUP BY r.id ORDER BY MIN(e.sequence)`, id)
	if err != nil {
		return err
	}
	type run struct {
		id, status  string
		first, last int64
	}
	var runs []run
	for rows.Next() {
		var r run
		if err = rows.Scan(&r.id, &r.status, &r.first, &r.last); err != nil {
			break
		}
		runs = append(runs, r)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return err
	}
	if legacy || len(runs) != len(native) {
		return fmt.Errorf("%w: historical turn boundaries cannot be verified", harness.ErrExecutionConflict)
	}
	for i, r := range runs {
		if r.status != "completed" {
			return fmt.Errorf("%w: historical turn did not complete", harness.ErrExecutionConflict)
		}
		n := native[i]
		if _, err = tx.ExecContext(ctx, `INSERT INTO harness_conversation_turns(session_id,event_id,turn_id,run_id,native_sequence,event_sequence,ordinal) VALUES(?,?,?,?,?,?,?)`, id, n.EventID, n.TurnID, r.id, n.nativeSequence, r.last, i+1); err != nil {
			return err
		}
	}
	return nil
}

func readEinoHistoryTx(ctx context.Context, tx *sql.Tx, id string, nativeThrough int64) ([]conversationPayload, error) {
	rows, err := tx.QueryContext(ctx, `SELECT seq,event_id,kind,payload FROM eino_session_events WHERE session_id=? AND seq<=? ORDER BY seq`, id, nativeThrough)
	if err != nil {
		return nil, err
	}
	var native []conversationPayload
	for rows.Next() {
		var p conversationPayload
		if err = rows.Scan(&p.sequence, &p.eventID, &p.kind, &p.data); err != nil {
			break
		}
		native = append(native, p)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	return native, err
}

func rewindEinoTx(ctx context.Context, tx *sql.Tx, req ConversationBranchRequest, state ConversationState, retained int) error {
	var events []*adk.SessionEvent[*schema.Message]
	if retained == 0 {
		empty := []*schema.Message{}
		events = append(events, &adk.SessionEvent[*schema.Message]{EventID: NewID(), Kind: adk.SessionEventMessagesReplaced, MessagesReplaced: &empty, Timestamp: time.Now().UTC()})
	} else {
		events = append(events, &adk.SessionEvent[*schema.Message]{EventID: NewID(), Kind: adk.SessionEventRollback, Rollback: &adk.SessionRollbackEvent{ToEventID: req.TargetEventID, FromEventID: state.Turns[len(state.Turns)-1].EventID}, Timestamp: time.Now().UTC()})
	}
	for _, event := range events {
		data, err := sqlite.EncodeSessionEvent(event)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO eino_session_events(session_id,event_id,kind,payload) VALUES(?,?,?,?)`, req.SessionID, event.EventID, string(event.Kind), data); err != nil {
			return err
		}
	}
	return nil
}
