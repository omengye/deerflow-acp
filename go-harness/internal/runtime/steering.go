package runtime

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
)

func migrateSteering(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS harness_steering (
 sequence INTEGER PRIMARY KEY AUTOINCREMENT,session_id TEXT NOT NULL REFERENCES harness_sessions(id),
 run_id TEXT NOT NULL,request_id TEXT NOT NULL,expected_version INTEGER NOT NULL,text TEXT NOT NULL,
 status TEXT NOT NULL,reason TEXT NOT NULL DEFAULT '',created_at TEXT NOT NULL,updated_at TEXT NOT NULL,
 UNIQUE(session_id,request_id));
 CREATE INDEX IF NOT EXISTS harness_steering_run ON harness_steering(session_id,run_id,sequence);
 CREATE TABLE IF NOT EXISTS harness_progress_replies (
 sequence INTEGER PRIMARY KEY REFERENCES harness_steering(sequence) ON DELETE CASCADE,
 id TEXT NOT NULL DEFAULT (lower(hex(randomblob(16)))), text TEXT NOT NULL,
 kind TEXT NOT NULL DEFAULT 'progress', queue_followup INTEGER NOT NULL DEFAULT 0);`)
	if err != nil {
		return err
	}
	for _, col := range []struct{ name, ddl string }{
		{"kind", "ALTER TABLE harness_progress_replies ADD COLUMN kind TEXT NOT NULL DEFAULT 'progress'"},
		{"queue_followup", "ALTER TABLE harness_progress_replies ADD COLUMN queue_followup INTEGER NOT NULL DEFAULT 0"},
	} {
		var exists bool
		if err = db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_table_info('harness_progress_replies') WHERE name=?)", col.name).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			if _, err = db.ExecContext(ctx, col.ddl); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Service) SteeringEnabled() bool {
	e, ok := s.Engine.(interface{ SteeringSupported() bool })
	return ok && e.SteeringSupported() && s.DurableExecutionsEnabled()
}

func scanSteering(row scanner) (harness.SteeringRecord, int64, error) {
	var item harness.SteeringRecord
	var version int64
	var created, updated string
	var replyID, replyText, replyKind sql.NullString
	var queueFollowup sql.NullInt64
	err := row.Scan(&item.Sequence, &item.RequestID, &item.SessionID, &item.RunID, &version, &item.Text, &item.Status, &item.Reason, &created, &updated, &replyID, &replyText, &replyKind, &queueFollowup)
	if errors.Is(err, sql.ErrNoRows) {
		return item, version, harness.ErrNotFound
	}
	if err != nil {
		return item, version, err
	}
	item.CreatedAt, err = time.Parse(time.RFC3339Nano, created)
	if replyID.Valid && replyText.Valid {
		kind := replyKind.String
		if kind == "progress" {
			kind = ""
		}
		item.Reply = &harness.ProgressReply{ID: replyID.String, Text: replyText.String, Kind: kind}
	}
	if queueFollowup.Valid && queueFollowup.Int64 != 0 {
		item.QueueFollowup = true
	}
	if err == nil {
		item.UpdatedAt, err = time.Parse(time.RFC3339Nano, updated)
	}
	return item, version, err
}

const steeringColumns = `sequence,request_id,session_id,run_id,expected_version,text,status,reason,created_at,updated_at,
 (SELECT p.id FROM harness_progress_replies p WHERE p.sequence=harness_steering.sequence),
 (SELECT p.text FROM harness_progress_replies p WHERE p.sequence=harness_steering.sequence),
 (SELECT p.kind FROM harness_progress_replies p WHERE p.sequence=harness_steering.sequence),
 (SELECT p.queue_followup FROM harness_progress_replies p WHERE p.sequence=harness_steering.sequence)`

func readSteering(ctx context.Context, q executionQuery, sessionID, requestID string) (harness.SteeringRecord, int64, error) {
	return scanSteering(q.QueryRowContext(ctx, `SELECT `+steeringColumns+` FROM harness_steering WHERE session_id=? AND request_id=?`, sessionID, requestID))
}

func (s *Service) SubmitSteering(ctx context.Context, owner, sessionID string, req harness.SteeringRequest) (harness.SteeringRecord, error) {
	var item harness.SteeringRecord
	if !s.SteeringEnabled() {
		return item, harness.ErrInvalidInput
	}
	if err := s.Coordinator.Authorize(sessionID, owner); err != nil {
		return item, err
	}
	req.Text = secrets.Mask(req.Text)
	if req.RunID == "" || len(req.RunID) > 256 || req.RequestID == "" || len(req.RequestID) > 128 || req.ExpectedVersion < 1 || len(req.Text) > 8192 || !utf8.ValidString(req.Text) || strings.TrimSpace(req.Text) == "" || strings.ContainsRune(req.Text, 0) {
		return item, harness.ErrInvalidInput
	}

	// Optional busy-turn auxiliary classification runs strictly OUTSIDE any
	// SQLite write transaction and only after the deterministic progress fast
	// path is ruled out.
	var sideResult BusyClassifyResult
	if req.ProgressReplies && s.BusyClassifier != nil && !isProgressQuestion(req.Text) {
		var classifyIn BusyClassifyInput
		shouldClassify := false
		_ = withExecutionTransaction(ctx, s.Store, func(tx *sql.Tx) error {
			if _, _, err := readSteering(ctx, tx, sessionID, req.RequestID); err == nil {
				return nil
			}
			mainID, err := personalHomeMainIDTx(ctx, tx)
			if err != nil || mainID == "" || mainID != sessionID {
				return nil
			}
			prefs, err := readPersonalPrefsTx(ctx, tx)
			if err != nil || !prefs.BusySideReply {
				return nil
			}
			row, err := readExecution(ctx, tx, sessionID, req.RunID)
			if err != nil || row.SourceKind != "" || row.State.Version != req.ExpectedVersion {
				return nil
			}
			if row.State.Status != harness.ExecutionRunning && row.State.Status != harness.ExecutionResuming && row.State.Status != harness.ExecutionWaitingInput {
				return nil
			}
			if s.Store.BudgetLedger != nil && (s.DailyProactiveLimits.MaxTokens > 0 || s.DailyProactiveLimits.MaxModelCalls > 0) {
				allowed, _, capErr := s.Store.BudgetLedger.AllowDailyTx(ctx, tx, "", budget.DailyBucketProactiveAuto, s.DailyProactiveLimits, 2048)
				if capErr != nil || !allowed {
					return nil
				}
			}
			classifyIn = BusyClassifyInput{
				SessionID:       sessionID,
				RunID:           req.RunID,
				SessionModel:    row.Config.Model,
				ExecutionStatus: string(row.State.Status),
				RecentContext:   recentConversationSnippetTx(ctx, tx, sessionID),
				UserText:        req.Text,
			}
			shouldClassify = true
			return nil
		})
		if shouldClassify {
			cCtx, cancel := context.WithTimeout(ctx, busyClassifyTimeout)
			res, cErr := s.BusyClassifier(cCtx, classifyIn)
			cancel()
			if res.Called && s.Store.BudgetLedger != nil {
				tokens := max(res.Usage.TotalTokens, res.Usage.InputTokens+res.Usage.OutputTokens)
				_ = s.Store.BudgetLedger.RecordStandaloneDailyUsage(context.Background(), "", budget.DailyBucketProactiveAuto, tokens, 1)
			}
			if cErr == nil && res.Reply != "" && (res.Decision == BusyDecisionChat || res.Decision == BusyDecisionNewWork) {
				sideResult = res
			}
		}
	}

	err := withExecutionTransaction(ctx, s.Store, func(tx *sql.Tx) error {
		if err := s.Coordinator.Authorize(sessionID, owner); err != nil {
			return err
		}
		previous, version, err := readSteering(ctx, tx, sessionID, req.RequestID)
		if err == nil {
			if previous.RunID != req.RunID || version != req.ExpectedVersion || previous.Text != req.Text {
				return harness.ErrExecutionConflict
			}
			item = previous
			return nil
		}
		if !errors.Is(err, harness.ErrNotFound) {
			return err
		}
		var count, bytes int
		if err = tx.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(length(CAST(text AS BLOB))),0) FROM harness_steering WHERE session_id=? AND run_id=?`, sessionID, req.RunID).Scan(&count, &bytes); err != nil {
			return err
		}
		if count >= 64 || bytes+len(req.Text) > 65536 {
			return harness.ErrInvalidInput
		}
		status, reason, answer, replyKind := "accepted", "", "", "progress"
		queueFollowup := 0
		row, err := readExecution(ctx, tx, sessionID, req.RunID)
		if errors.Is(err, harness.ErrNotFound) {
			status, reason = "rejected", "run_not_found"
		} else if err != nil {
			return err
		} else {
			switch {
			case row.SourceKind != "":
				status, reason = "rejected", "not_foreground_root"
			case row.State.Version != req.ExpectedVersion:
				status, reason = "rejected", "execution_changed"
			case req.ProgressReplies && row.State.Status == harness.ExecutionWaitingInput && row.Manifest != nil && len(row.Manifest.TaskWaits) > 0 && isProgressQuestion(req.Text):
				answer, err = s.Store.waitProgress(ctx, tx, row, req.Text)
				if err != nil {
					return err
				}
				status = "answered"
			case row.State.Status != harness.ExecutionRunning && row.State.Status != harness.ExecutionResuming && row.State.Status != harness.ExecutionWaitingInput:
				status, reason = "rejected", "execution_ended"
			case sideResult.Decision == BusyDecisionChat && sideResult.Reply != "":
				status, answer, replyKind = "answered", sideResult.Reply, "side_reply"
			case sideResult.Decision == BusyDecisionNewWork && sideResult.Reply != "":
				status, answer, replyKind, queueFollowup = "answered", sideResult.Reply, "queued_ack", 1
			}
		}
		now := timestamp()
		if _, err = tx.ExecContext(ctx, `INSERT INTO harness_steering(session_id,run_id,request_id,expected_version,text,status,reason,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?)`, sessionID, req.RunID, req.RequestID, req.ExpectedVersion, req.Text, status, reason, now, now); err != nil {
			return err
		}
		if status == "answered" {
			if _, err = tx.ExecContext(ctx, `INSERT INTO harness_progress_replies(sequence,text,kind,queue_followup) SELECT sequence,?,?,? FROM harness_steering WHERE session_id=? AND request_id=?`, answer, replyKind, queueFollowup, sessionID, req.RequestID); err != nil {
				return err
			}
		}
		item, _, err = readSteering(ctx, tx, sessionID, req.RequestID)
		return err
	})
	return item, err
}

func steeringRows(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, sessionID, runID string, after int64, activeOnly bool) ([]harness.SteeringRecord, error) {
	query := `SELECT ` + steeringColumns + ` FROM harness_steering WHERE session_id=? AND (?='' OR run_id=?) AND sequence>?`
	if activeOnly {
		query += ` AND status IN ('accepted','applied')`
	}
	order := ` ORDER BY sequence LIMIT 64`
	if runID == "" {
		order = ` ORDER BY sequence DESC LIMIT 64`
	}
	rows, err := q.QueryContext(ctx, query+order, sessionID, runID, runID, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []harness.SteeringRecord{}
	for rows.Next() {
		item, _, err := scanSteering(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if runID == "" {
		slices.Reverse(items)
	}
	return items, rows.Err()
}

func (s *Service) ListSteering(ctx context.Context, owner, sessionID, runID string) (harness.SteeringList, error) {
	result := harness.SteeringList{SessionID: sessionID, RunID: runID, Items: []harness.SteeringRecord{}}
	if err := s.Coordinator.Authorize(sessionID, owner); err != nil {
		return result, err
	}
	if len(runID) > 256 {
		return result, harness.ErrInvalidInput
	}
	var err error
	result.Items, err = steeringRows(ctx, s.Store.db, sessionID, runID, 0, false)
	return result, err
}

func rejectPendingSteeringTx(ctx context.Context, tx *sql.Tx, runID, reason string) error {
	_, err := tx.ExecContext(ctx, `UPDATE harness_steering SET status='rejected',reason=?,updated_at=? WHERE run_id=? AND status='accepted'`, reason, timestamp(), runID)
	return err
}

func pendingSteering(ctx context.Context, tx *sql.Tx, sessionID, runID string) (bool, error) {
	var pending bool
	err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM harness_steering WHERE session_id=? AND run_id=? AND status='accepted')", sessionID, runID).Scan(&pending)
	return pending, err
}

func (s *Service) steeringContext(ctx context.Context, lease ExecutionLease, emit harness.EventHandler) context.Context {
	return interaction.WithSteering(ctx, interaction.SteeringFeed{
		Pending: func(ctx context.Context) (bool, error) {
			var pending bool
			err := withExecutionTransaction(ctx, s.Store, func(tx *sql.Tx) error {
				row, err := checkExecutionLease(ctx, tx, lease)
				if err != nil || row.SourceKind != "" {
					return err
				}
				pending, err = pendingSteering(ctx, tx, lease.Scope.SessionID, lease.Scope.MemberID)
				return err
			})
			return pending, err
		},
		Read: func(ctx context.Context, after int64) ([]harness.SteeringRecord, error) {
			var items []harness.SteeringRecord
			err := withExecutionTransaction(ctx, s.Store, func(tx *sql.Tx) error {
				row, err := checkExecutionLease(ctx, tx, lease)
				if err != nil {
					return err
				}
				if row.SourceKind != "" {
					return nil
				}
				items, err = steeringRows(ctx, tx, lease.Scope.SessionID, lease.Scope.MemberID, after, true)
				return err
			})
			return items, err
		},
		Applied: func(ctx context.Context, sequences []int64) error {
			var events []harness.RunEvent
			err := withExecutionTransaction(ctx, s.Store, func(tx *sql.Tx) error {
				row, err := checkExecutionLease(ctx, tx, lease)
				if err != nil {
					return err
				}
				if row.SourceKind != "" {
					return harness.ErrPermissionDenied
				}
				for _, sequence := range sequences {
					result, err := tx.ExecContext(ctx, `UPDATE harness_steering SET status='applied',updated_at=? WHERE session_id=? AND run_id=? AND sequence=? AND status='accepted'`, timestamp(), lease.Scope.SessionID, lease.Scope.MemberID, sequence)
					if err != nil {
						return err
					}
					changed, err := result.RowsAffected()
					if err != nil {
						return err
					}
					if changed == 0 {
						continue
					}
					item, _, err := scanSteering(tx.QueryRowContext(ctx, `SELECT `+steeringColumns+` FROM harness_steering WHERE sequence=?`, sequence))
					if err != nil {
						return err
					}
					event := harness.RunEvent{SessionID: item.SessionID, RunID: item.RunID, Kind: "steering_updated", Steering: &item}
					data, err := json.Marshal(event)
					if err != nil {
						return err
					}
					if _, err = tx.ExecContext(ctx, `INSERT INTO harness_events(session_id,run_id,event) VALUES(?,?,?)`, item.SessionID, item.RunID, data); err != nil {
						return err
					}
					events = append(events, event)
				}
				return nil
			})
			if err == nil && emit != nil {
				for _, event := range events {
					_ = emit(ctx, event)
				}
			}
			return err
		},
	})
}

// Status notifications may repeat after a resume; records are authoritative
// and merge by sequence/status. A disconnected observer recovers through list.
func (s *Service) publishSteeringStates(sessionID, runID string, emit harness.EventHandler) {
	if emit == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	items, err := steeringRows(ctx, s.Store.db, sessionID, runID, 0, false)
	if err != nil {
		return
	}
	for i := range items {
		_ = emit(ctx, harness.RunEvent{SessionID: sessionID, RunID: runID, Kind: "steering_updated", Steering: &items[i]})
	}
}
