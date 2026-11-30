package runtime

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
)

func TestIdleRecoveryFencesOrphanAndPreservesToolEvidence(t *testing.T) {
	f := newExecutionFixture(t)
	f.s.BudgetLedger = f.ledger
	ctx := context.Background()
	f.pending(t)
	f.suspend(t)
	lease := f.resume(t, "original")
	grant := f.grant(t, lease)
	mustExecutionTx(t, f, func(tx *sql.Tx) error { return f.dispatch(tx, lease, grant) })
	if _, err := f.ledger.ReserveModel(ctx, lease.Scope, budget.ModelRequest{OperationID: NewID(), Digest: "in-flight", InputTokens: 1, MaxOutputTokens: 10}); err != nil {
		t.Fatal(err)
	}
	service := NewService(f.s, &durableRuntimeEngine{t: t}, "test")
	id := f.req.Session.ID
	if _, err := service.Coordinator.Attach(id, "owner"); err != nil {
		t.Fatal(err)
	}
	_, release, err := service.Coordinator.Begin(ctx, id, "owner")
	if err != nil {
		t.Fatal(err)
	}
	live, err := service.Execution(ctx, "owner", id, f.req.RunID)
	release()
	if err != nil || !executionInFlight(live.Status) {
		t.Fatalf("active worker reclaimed: %+v %v", live, err)
	}
	// After the crashed attempt the checkpoint predates an actual dispatch.
	// Reading the execution while idle must fence the orphan, not repeat it.
	state, err := service.Execution(ctx, "owner", id, f.req.RunID)
	if err != nil || state.Status != harness.ExecutionFailed || state.Resumable {
		t.Fatalf("orphan not closed: %+v %v", state, err)
	}
	for range 2 {
		again, err := service.Execution(ctx, "owner", id, f.req.RunID)
		if err != nil || again.Version != state.Version {
			t.Fatal("repeated recovery changed the committed version", again, err)
		}
	}
	if err := executionTx(ctx, f.s, func(tx *sql.Tx) error { return f.dispatch(tx, lease, grant) }); !errors.Is(err, harness.ErrExecutionConflict) {
		t.Fatal("retired attempt admitted a dispatch", err)
	}
	receipt, err := readReceipt(ctx, f.s.db, id, f.req.RunID, "write")
	if err != nil || receipt.State != harness.ReceiptUncertain {
		t.Fatal("unknown external effect was lost", receipt, err)
	}
	var attempt string
	if err := f.s.db.QueryRow(`SELECT state FROM budget_attempts WHERE id=?`, lease.Scope.AttemptID).Scan(&attempt); err != nil || attempt != "unknown" {
		t.Fatal("unknown accounting was lost", attempt, err)
	}
	next, err := service.Run(ctx, "owner", id, []harness.Content{{Type: "text", Text: "fresh turn"}}, nil, nil)
	if err != nil || next.Execution == nil || next.Execution.RunID == f.req.RunID {
		t.Fatal("failed attempt locked the next user turn", next, err)
	}
}

func TestFinalizeCommitCanBeReadAgainWithoutRunningEffects(t *testing.T) {
	f := newExecutionFixture(t)
	f.s.BudgetLedger = f.ledger
	s := NewService(f.s, nil, "")
	ctx := context.Background()
	type outcome struct {
		result harness.RunResult
		err    error
	}
	start := make(chan struct{})
	outcomes := make(chan outcome, 2)
	for range 2 {
		go func() {
			<-start
			result, err := s.finishExecutionAttempt(ctx, f.lease, harness.RunResult{StopReason: "end_turn"}, nil, nil)
			outcomes <- outcome{result: result, err: err}
		}()
	}
	close(start)
	var version int64
	for range 2 {
		got := <-outcomes
		if got.err != nil || got.result.Execution == nil || got.result.Execution.Status != harness.ExecutionCompleted {
			t.Fatal("finalization", got.result, got.err)
		}
		if version != 0 && got.result.Execution.Version != version {
			t.Fatal("duplicate finalization advanced execution")
		}
		version = got.result.Execution.Version
	}
	var audits int
	if err := f.s.db.QueryRow(`SELECT COUNT(*) FROM harness_execution_audits WHERE run_id=? AND kind='attempt_ended'`, f.req.RunID).Scan(&audits); err != nil || audits != 1 {
		t.Fatal("finalization was published more than once", audits, err)
	}
}

func TestFinalizationFailureReportsDurableStateAndCanRecoverOnLookup(t *testing.T) {
	f := newExecutionFixture(t)
	f.s.BudgetLedger = f.ledger
	f.pending(t)
	s := NewService(f.s, nil, "")
	ctx := context.Background()
	if _, err := s.Coordinator.Attach(f.req.Session.ID, "owner"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.db.Exec(`CREATE TRIGGER fail_terminal BEFORE UPDATE OF status ON harness_executions WHEN NEW.status='failed' BEGIN SELECT RAISE(ABORT,'fixture terminal storage failure'); END`); err != nil {
		t.Fatal(err)
	}
	cause := errors.New("tool failure")
	result, err := s.finishExecutionAttempt(ctx, f.lease, harness.RunResult{}, cause, nil)
	if !errors.Is(err, cause) || !errors.Is(err, harness.ErrExecutionCleanupPending) || result.Execution == nil || result.Execution.Status != harness.ExecutionSuspending {
		t.Fatal("storage rollback hid the recovery state", result, err)
	}
	if _, err = s.Load(ctx, "owner", f.req.Session.ID, f.req.Session.CWD, false, nil); !errors.Is(err, harness.ErrExecutionCleanupPending) {
		t.Fatal("attach lost the recovery error", err)
	}
	if _, err = s.Run(ctx, "owner", f.req.Session.ID, f.req.Input, nil, nil); !errors.Is(err, harness.ErrExecutionCleanupPending) {
		t.Fatal("prompt admission lost the recovery error", err)
	}
	if _, err = f.s.db.Exec(`DROP TRIGGER fail_terminal`); err != nil {
		t.Fatal(err)
	}
	state, err := s.Execution(ctx, "owner", f.req.Session.ID, f.req.RunID)
	if err != nil || state.Status != harness.ExecutionFailed || len(state.WaitingInputs) != 0 {
		t.Fatal("lookup failed to reconcile after storage recovered", state, err)
	}
}

func TestStartupAfterBudgetLeaseExpiresAtAValidCheckpoint(t *testing.T) {
	f := newExecutionFixture(t)
	f.s.BudgetLedger = f.ledger
	f.pending(t)
	f.suspend(t)
	lease := f.resume(t, "stopped-host")
	if _, err := f.s.db.Exec(`UPDATE budget_attempts SET lease_ns=0 WHERE id=?`, lease.Scope.AttemptID); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := f.s.ReconcileInterrupted(ctx); err != nil {
		t.Fatal("expired lease prevented host startup", err)
	}
	state, err := f.s.Execution(ctx, f.req.Session.ID, f.req.RunID)
	if err != nil || state.Status != harness.ExecutionFailed || state.Resumable {
		t.Fatal("unknown accounting allowed replay", state, err)
	}
}

func TestIdleLookupRestoresAnExactCheckpoint(t *testing.T) {
	f := newExecutionFixture(t)
	f.s.BudgetLedger = f.ledger
	f.pending(t)
	f.suspend(t)
	lease := f.resume(t, "old-owner")
	f.grant(t, lease)
	s := NewService(f.s, nil, "")
	ctx := context.Background()
	if _, err := s.Coordinator.Attach(f.req.Session.ID, "new-owner"); err != nil {
		t.Fatal(err)
	}
	state, err := s.Execution(ctx, "new-owner", f.req.Session.ID, "")
	if err != nil || state.Status != harness.ExecutionWaitingInput || !state.Resumable || len(state.WaitingInputs) != 1 {
		t.Fatal("matching checkpoint lost", state, err)
	}
	replacement := f.resume(t, "new-owner")
	if replacement.Scope.Fence <= lease.Scope.Fence || replacement.Scope.AttemptID == lease.Scope.AttemptID {
		t.Fatal("old attempt was reused")
	}
}

func TestFinalizationRetriesOnlyTransientTransactions(t *testing.T) {
	f := newExecutionFixture(t)
	tries := 0
	err := f.s.retryExecutionFinalization(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		tries++
		if _, err := tx.ExecContext(ctx, `INSERT INTO harness_execution_audits(run_id,attempt_id,kind,data,created_at) VALUES(?,?,'retry_probe','{}',?)`, f.req.RunID, f.lease.Scope.AttemptID, timestamp()); err != nil {
			return err
		}
		if tries == 1 {
			return driver.ErrBadConn
		}
		return nil
	})
	var count int
	if err != nil || tries != 2 {
		t.Fatal(tries, err)
	}
	if err = f.s.db.QueryRow(`SELECT count(*) FROM harness_execution_audits WHERE kind='retry_probe'`).Scan(&count); err != nil || count != 1 {
		t.Fatal("partial first transaction survived", count, err)
	}
	tries = 0
	err = f.s.retryExecutionFinalization(context.Background(), func(context.Context, *sql.Tx) error {
		tries++
		return harness.ErrExecutionConflict
	})
	if !errors.Is(err, harness.ErrExecutionConflict) || tries != 1 {
		t.Fatal("stale attempt was retried", tries, err)
	}
}
