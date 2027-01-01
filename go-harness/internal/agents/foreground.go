package agents

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// PrivateSessionID places a role under its owner's session generation.
func PrivateSessionID(native, id string) string {
	return "df-role:" + native + ":" + strings.TrimPrefix(id, "role/")
}

// ForegroundRoleID binds a task call to the run and its immediate parent.
// Preserve the original first-level identity for existing task trees.
func ForegroundRoleID(runID, parentID, callID string) string {
	raw := []byte(runID + "\x00" + callID)
	if parentID != "" {
		raw, _ = json.Marshal([]string{runID, parentID, callID})
	}
	return fmt.Sprintf("role/%x", sha256.Sum256(raw))
}

type ForegroundTask struct {
	RunID, CallID, OperationID string
	Parent                     *Attempt
	Resume                     bool
}

type foregroundLease struct {
	attempt *Attempt
	parent  *foregroundLease
}
type foregroundLeaseKey struct{}

// WithForegroundAttempt keeps the live lease separate from serializable role
// identity. A checkpoint, permission intent or model cannot fabricate it.
func WithForegroundAttempt(ctx context.Context, attempt *Attempt) context.Context {
	parent, _ := ctx.Value(foregroundLeaseKey{}).(*foregroundLease)
	return context.WithValue(ctx, foregroundLeaseKey{}, &foregroundLease{attempt, parent})
}

// CheckForegroundAttemptTx fences both the leaf and any synchronously waiting
// ancestors in the transaction preparing or consuming an approval.
func CheckForegroundAttemptTx(ctx context.Context, tx *sql.Tx, root, id string) error {
	lease, _ := ctx.Value(foregroundLeaseKey{}).(*foregroundLease)
	if lease == nil || lease.attempt == nil || lease.attempt.invocation != id {
		return ErrAttemptConflict
	}
	for ; lease != nil; lease = lease.parent {
		if lease.attempt == nil || lease.attempt.root != root {
			return ErrAttemptConflict
		}
		if err := lease.attempt.CheckTx(ctx, tx); err != nil {
			return err
		}
	}
	return nil
}

// BeginForegroundAttempt binds a resumable synchronous role to its counted
// orchestration call. Re-entry consumes a joined waiting state, never another
// task registration, a stale lease, or a completed result.
func (c *Controller) BeginForegroundAttempt(ctx context.Context, in Invocation, task ForegroundTask, concurrency, tasks int, limit time.Duration) (*Attempt, error) {
	if !c.Durable() || task.RunID == "" || task.CallID == "" || task.OperationID == "" ||
		in.ID != ForegroundRoleID(task.RunID, in.ParentID, task.CallID) || (task.Parent == nil) != (in.ParentID == "") {
		return nil, ErrInvocationConflict
	}
	return c.beginAttempt(ctx, in.ID, limit, func(tx *sql.Tx) error {
		if parent := task.Parent; parent != nil {
			if parent.controller != c || parent.root != in.RootID || parent.invocation != in.ParentID {
				return ErrInvocationConflict
			}
			if err := parent.CheckTx(ctx, tx); err != nil {
				return err
			}
		}
		if task.Resume {
			var waiting bool
			err := tx.QueryRowContext(ctx, `SELECT s.state='waiting_input' AND a.state='ended' AND s.attempt_id=a.id
FROM harness_foreground_delegations d
JOIN harness_agent_states s ON s.invocation_id=d.invocation_id AND s.root_id=?
JOIN harness_agent_attempts a ON a.invocation_id=d.invocation_id
WHERE d.invocation_id=? AND d.run_id=? AND d.tool_call_id=? AND d.operation_id=?
ORDER BY a.rowid DESC LIMIT 1`, in.RootID, in.ID, task.RunID, task.CallID, task.OperationID).Scan(&waiting)
			if errors.Is(err, sql.ErrNoRows) || err == nil && !waiting {
				return ErrInvocationConflict
			}
			if err != nil {
				return err
			}
		} else {
			var exists bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM harness_agent_invocations WHERE id=?)`, in.ID).Scan(&exists); err != nil {
				return err
			}
			if exists {
				return ErrInvocationConflict
			}
		}
		if err := c.RegisterTx(ctx, tx, in, concurrency, tasks); err != nil {
			return err
		}
		if !task.Resume {
			_, err := tx.ExecContext(ctx, `INSERT INTO harness_foreground_delegations(invocation_id,run_id,tool_call_id,operation_id) VALUES(?,?,?,?)`, in.ID, task.RunID, task.CallID, task.OperationID)
			return err
		}
		return nil
	})
}
