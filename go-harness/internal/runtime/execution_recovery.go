package runtime

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	sqlitecodes "modernc.org/sqlite/lib"
)

func executionInFlight(status harness.ExecutionStatus) bool {
	return status == harness.ExecutionRunning || status == harness.ExecutionResuming || status == harness.ExecutionSuspending
}

// recoverIdleExecution requires exclusive session admission. The coordinator
// releases it only after the old worker and all tool callbacks have joined.
// The host lock excludes a second process. Elapsed time alone proves neither.
func (s *Service) recoverIdleExecution(ctx context.Context, sessionID, expectedRunID string) error {
	if s.Store.BudgetLedger == nil {
		return nil
	}
	var runID string
	err := s.Store.db.QueryRowContext(ctx, `SELECT run_id FROM harness_executions WHERE session_id=? AND status IN ('running','suspending','resuming')`, sessionID).Scan(&runID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil || expectedRunID != "" && expectedRunID != runID {
		return err
	}
	err = withExecutionTransaction(ctx, s.Store, func(tx *sql.Tx) error {
		return s.recoverIdleExecutionTx(ctx, tx, sessionID, runID)
	})
	if err != nil {
		return errors.Join(harness.ErrExecutionCleanupPending, err)
	}
	return nil
}

func (s *Service) recoverIdleExecutionTx(ctx context.Context, tx *sql.Tx, sessionID, runID string) error {
	recovery, err := s.Store.recoverExecutionTx(ctx, tx, sessionID, runID)
	if err != nil {
		return err
	}
	outcome := budget.OutcomeFailed
	if recovery.Status == harness.ExecutionWaitingInput {
		outcome = budget.OutcomeWaitingInput
	}
	err = s.Store.BudgetLedger.EndAttemptTx(ctx, tx, recovery.Scope, outcome)
	if errors.Is(err, budget.ErrUnknown) {
		if recovery.Status == harness.ExecutionWaitingInput {
			if err = s.Store.blockRecoveredExecutionTx(ctx, tx, recovery.Scope); err != nil {
				return err
			}
			recovery.Status = harness.ExecutionFailed
		}
		err = s.Store.BudgetLedger.EndAttemptTx(ctx, tx, recovery.Scope, budget.OutcomeInterrupted)
	}
	if err != nil {
		return err
	}
	var hasAgentAttempts bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='harness_agent_attempts')`).Scan(&hasAgentAttempts); err != nil {
		return err
	}
	if hasAgentAttempts {
		if _, err = tx.ExecContext(ctx, `UPDATE harness_agent_attempts SET state='interrupted' WHERE state='active' AND invocation_id IN (SELECT id FROM harness_agent_invocations WHERE root_id=?)`, recovery.Scope.RootBudgetID); err != nil {
			return err
		}
	}
	if s.Memory == nil {
		return nil
	}
	if _, err = s.Memory.SettleStagingTx(ctx, tx, runID, recovery.Scope.AttemptID, false); err != nil {
		return err
	}
	return s.Memory.SettleInputDecisionTx(ctx, tx, runID, recovery.Status, false)
}

// Finalization repeats only the database transaction, never the execution.
// Take a fresh time budget on retry so a temporary pool wait can subside.
func (s *Store) retryExecutionFinalization(ctx context.Context, finalize func(context.Context, *sql.Tx) error) error {
	ctx = context.WithoutCancel(ctx)
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		persist, cancel := context.WithTimeout(ctx, 10*time.Second)
		err = withExecutionTransaction(persist, s, func(tx *sql.Tx) error { return finalize(persist, tx) })
		if errors.Is(err, sql.ErrTxDone) && errors.Is(persist.Err(), context.DeadlineExceeded) {
			err = errors.Join(context.DeadlineExceeded, err)
		}
		cancel()
		if err == nil || !retryableExecutionWrite(err) {
			break
		}
	}
	return err
}

func retryableExecutionWrite(err error) bool {
	var dbErr interface{ Code() int }
	if errors.As(err, &dbErr) {
		switch dbErr.Code() & 0xff {
		case sqlitecodes.SQLITE_BUSY, sqlitecodes.SQLITE_LOCKED:
			return true
		}
	}
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, driver.ErrBadConn)
}

// A retry after a lost commit acknowledgement sees the original durable outcome.
// A successor attempt or another owner must never be finalized by this caller.
func completedAttemptOutcome(ctx context.Context, tx *sql.Tx, lease ExecutionLease) (harness.ExecutionState, string, bool, error) {
	row, err := readExecution(ctx, tx, lease.Scope.SessionID, lease.Scope.MemberID)
	if err != nil {
		return row.State, "", false, err
	}
	if row.State.AttemptID != lease.Scope.AttemptID || row.State.Attempt != lease.Scope.Fence || row.RootBudgetID != lease.Scope.RootBudgetID || row.State.InputID != lease.InputID {
		return row.State, "", false, harness.ErrExecutionConflict
	}
	if executionInFlight(row.State.Status) {
		return row.State, "", false, nil
	}
	var reason, status, owner string
	err = tx.QueryRowContext(ctx, `SELECT r.stop_reason,a.status,a.owner_id FROM harness_runs r JOIN harness_execution_attempts a ON a.run_id=r.id WHERE r.id=? AND a.id=? AND a.ordinal=?`, lease.Scope.MemberID, lease.Scope.AttemptID, lease.Scope.Fence).Scan(&reason, &status, &owner)
	if err == nil && (status == "running" || status == "interrupted" || owner != lease.OwnerID) {
		err = harness.ErrExecutionConflict
	}
	if row.State.Status == harness.ExecutionWaitingInput {
		reason = "waiting_input"
	}
	return row.State, reason, err == nil, err
}
