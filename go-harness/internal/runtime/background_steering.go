package runtime

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
)

func migrateBackgroundSteering(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS harness_background_steering(
 sequence INTEGER PRIMARY KEY AUTOINCREMENT,
 root_session_id TEXT NOT NULL,
 root_budget_id TEXT NOT NULL DEFAULT '',
 task_id TEXT NOT NULL,
 request_id TEXT NOT NULL,
 expected_version INTEGER NOT NULL DEFAULT 0,
 text TEXT NOT NULL,
 status TEXT NOT NULL,
 reason TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL,
 updated_at TEXT NOT NULL,
 UNIQUE(task_id, request_id)
);
CREATE INDEX IF NOT EXISTS harness_background_steering_task ON harness_background_steering(task_id, sequence);`)
	return err
}

func scanBackgroundSteering(row scanner) (harness.BackgroundSteeringRecord, int64, error) {
	var item harness.BackgroundSteeringRecord
	var version int64
	var created, updated string
	err := row.Scan(&item.Sequence, &item.RequestID, &item.SessionID, &item.RootBudgetID, &item.TaskID, &version, &item.Text, &item.Status, &item.Reason, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return item, version, harness.ErrNotFound
	}
	if err != nil {
		return item, version, err
	}
	item.CreatedAt, err = time.Parse(time.RFC3339Nano, created)
	if err == nil {
		item.UpdatedAt, err = time.Parse(time.RFC3339Nano, updated)
	}
	return item, version, err
}

const backgroundSteeringColumns = `sequence,request_id,root_session_id,root_budget_id,task_id,expected_version,text,status,reason,created_at,updated_at`

func readBackgroundSteering(ctx context.Context, q executionQuery, taskID, requestID string) (harness.BackgroundSteeringRecord, int64, error) {
	return scanBackgroundSteering(q.QueryRowContext(ctx, `SELECT `+backgroundSteeringColumns+` FROM harness_background_steering WHERE task_id=? AND request_id=?`, taskID, requestID))
}

// SubmitBackgroundSteering submits a durable incremental instruction to a
// running or pending native background task owned by rootSessionID.
func (s *Service) SubmitBackgroundSteering(ctx context.Context, owner, rootSessionID string, req harness.BackgroundSteeringRequest) (harness.BackgroundSteeringRecord, error) {
	var item harness.BackgroundSteeringRecord
	if err := s.Coordinator.Authorize(rootSessionID, owner); err != nil {
		return item, err
	}
	req.Text = secrets.Mask(req.Text)
	if req.TaskID == "" || len(req.TaskID) > 256 || req.RequestID == "" || len(req.RequestID) > 128 || req.ExpectedVersion < 0 ||
		len(req.Text) > 8192 || !utf8.ValidString(req.Text) || strings.TrimSpace(req.Text) == "" || strings.ContainsRune(req.Text, 0) {
		return item, harness.ErrInvalidInput
	}
	accepted := false
	err := withExecutionTransaction(ctx, s.Store, func(tx *sql.Tx) error {
		if err := s.Coordinator.Authorize(rootSessionID, owner); err != nil {
			return err
		}
		previous, prevVersion, err := readBackgroundSteering(ctx, tx, req.TaskID, req.RequestID)
		if err == nil {
			if previous.SessionID != rootSessionID || prevVersion != req.ExpectedVersion || previous.Text != req.Text {
				return harness.ErrExecutionConflict
			}
			item = previous
			return nil
		}
		if !errors.Is(err, harness.ErrNotFound) {
			return err
		}
		var count, totalBytes int
		if err = tx.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(length(CAST(text AS BLOB))),0) FROM harness_background_steering WHERE task_id=?`, req.TaskID).Scan(&count, &totalBytes); err != nil {
			return err
		}
		if count >= 32 || totalBytes+len(req.Text) > 65536 {
			return harness.ErrInvalidInput
		}

		status, reason, rootBudgetID := "accepted", "", ""
		var taskStatus string
		var taskVersion int64
		var specPayload []byte
		var bindingPayload []byte
		err = tx.QueryRowContext(ctx, `SELECT t.status,t.version,s.payload,b.payload
 FROM harness_background_tree tr
 JOIN eino_background_tasks t ON t.id=tr.task_id
 JOIN harness_background_specs s ON s.task_id=tr.task_id
 JOIN harness_background_bindings b ON b.task_id=tr.task_id
 WHERE tr.task_id=? AND tr.root_session_id=?`, req.TaskID, rootSessionID).Scan(&taskStatus, &taskVersion, &specPayload, &bindingPayload)
		if errors.Is(err, sql.ErrNoRows) {
			status, reason = "rejected", "task_not_found"
		} else if err != nil {
			return err
		} else {
			var spec BackgroundExecutionSpec
			var binding struct {
				RootBudgetID string `json:"RootBudgetID"`
			}
			_ = json.Unmarshal(specPayload, &spec)
			_ = json.Unmarshal(bindingPayload, &binding)
			rootBudgetID = binding.RootBudgetID
			switch {
			case spec.External != nil:
				status, reason = "rejected", "external_unsupported"
			case req.ExpectedVersion > 0 && taskVersion != req.ExpectedVersion:
				status, reason = "rejected", "task_changed"
			case taskStatus == "waiting_input":
				status, reason = "rejected", "waiting_approval"
			case taskStatus != "pending" && taskStatus != "running":
				status, reason = "rejected", "task_ended"
			}
		}
		now := timestamp()
		if _, err = tx.ExecContext(ctx, `INSERT INTO harness_background_steering(root_session_id,root_budget_id,task_id,request_id,expected_version,text,status,reason,created_at,updated_at)
 VALUES(?,?,?,?,?,?,?,?,?,?)`, rootSessionID, rootBudgetID, req.TaskID, req.RequestID, req.ExpectedVersion, req.Text, status, reason, now, now); err != nil {
			return err
		}
		accepted = status == "accepted"
		item, _, err = readBackgroundSteering(ctx, tx, req.TaskID, req.RequestID)
		return err
	})
	if err == nil && accepted {
		s.NotifySessionChanged(rootSessionID)
	}
	return item, err
}

// RejectPendingBackgroundSteeringTx marks any unapplied task steering rows as
// rejected when the task leaves active execution.
func RejectPendingBackgroundSteeringTx(ctx context.Context, tx *sql.Tx, taskID, reason string) error {
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='harness_background_steering')`).Scan(&exists); err != nil || !exists {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE harness_background_steering SET status='rejected',reason=?,updated_at=? WHERE task_id=? AND status='accepted'`, reason, timestamp(), taskID)
	return err
}

// TaskSteeringFeed builds a lease-fenced interaction.SteeringFeed scoped
// strictly to one native background task attempt.
func (s *Service) TaskSteeringFeed(rootSessionID, taskID string, checkLease func(context.Context, *sql.Tx) error) interaction.SteeringFeed {
	return interaction.SteeringFeed{
		Pending: func(ctx context.Context) (bool, error) {
			var pending bool
			err := withExecutionTransaction(ctx, s.Store, func(tx *sql.Tx) error {
				if checkLease != nil {
					if err := checkLease(ctx, tx); err != nil {
						return err
					}
				}
				return tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM harness_background_steering WHERE task_id=? AND status='accepted')`, taskID).Scan(&pending)
			})
			return pending, err
		},
		Read: func(ctx context.Context, after int64) ([]harness.SteeringRecord, error) {
			var out []harness.SteeringRecord
			err := withExecutionTransaction(ctx, s.Store, func(tx *sql.Tx) error {
				if checkLease != nil {
					if err := checkLease(ctx, tx); err != nil {
						return err
					}
				}
				rows, err := tx.QueryContext(ctx, `SELECT `+backgroundSteeringColumns+` FROM harness_background_steering WHERE task_id=? AND sequence>? AND status IN ('accepted','applied') ORDER BY sequence LIMIT 32`, taskID, after)
				if err != nil {
					return err
				}
				defer rows.Close()
				for rows.Next() {
					rec, _, err := scanBackgroundSteering(rows)
					if err != nil {
						return err
					}
					out = append(out, harness.SteeringRecord{
						Sequence:  rec.Sequence,
						RequestID: rec.RequestID,
						SessionID: rec.SessionID,
						RunID:     rec.TaskID,
						Text:      rec.Text,
						Status:    rec.Status,
						Reason:    rec.Reason,
						CreatedAt: rec.CreatedAt,
						UpdatedAt: rec.UpdatedAt,
					})
				}
				return rows.Err()
			})
			return out, err
		},
		Applied: func(ctx context.Context, sequences []int64) error {
			changedAny := false
			err := withExecutionTransaction(ctx, s.Store, func(tx *sql.Tx) error {
				if checkLease != nil {
					if err := checkLease(ctx, tx); err != nil {
						return err
					}
				}
				for _, seq := range sequences {
					res, err := tx.ExecContext(ctx, `UPDATE harness_background_steering SET status='applied',updated_at=? WHERE task_id=? AND sequence=? AND status='accepted'`, timestamp(), taskID, seq)
					if err != nil {
						return err
					}
					if n, _ := res.RowsAffected(); n > 0 {
						changedAny = true
					}
				}
				return nil
			})
			if err == nil && changedAny {
				s.NotifySessionChanged(rootSessionID)
			}
			return err
		},
	}
}
