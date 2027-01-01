package runtime

import (
	"context"
	"database/sql"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/agents"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
)

func budgetService(t *testing.T, limits harness.BudgetLimits, config budget.Config) (*Service, *sqlite.Store, *budget.Ledger, harness.Session) {
	t.Helper()
	return budgetServiceWithEngine(t, limits, config, EngineEino)
}

func budgetServiceWithEngine(t *testing.T, limits harness.BudgetLimits, config budget.Config, engine string) (*Service, *sqlite.Store, *budget.Ledger, harness.Session) {
	t.Helper()
	ctx := context.Background()
	store, native := newSessionTestStore(t)
	if engine == EngineADK {
		enableADK(t, store)
	}
	ledger, err := budget.New(native.DB(), config)
	if err != nil {
		t.Fatal(err)
	}
	store.BudgetLedger, store.BudgetLimits = ledger, limits
	service := NewService(store, nil, "test")
	x, err := service.NewSession(ctx, "owner", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return service, native, ledger, x
}

func TestRuntimeBudgetAdmissionAndTerminalTransactions(t *testing.T) {
	ctx := context.Background()
	s, native, ledger, x := budgetService(t, harness.BudgetLimits{MaxModelCalls: 3, MaxTokens: 2000}, budget.Config{})
	if _, err := native.DB().Exec(`CREATE TRIGGER fail_input BEFORE INSERT ON harness_inputs BEGIN SELECT RAISE(ABORT,'input failure'); END`); err != nil {
		t.Fatal(err)
	}
	req := harness.RunRequest{Session: x, RunID: NewID(), InputID: NewID(), Input: []harness.Content{{Type: "text", Text: "question"}}}
	req.RootBudgetID = req.RunID
	if err := s.Store.BeginRun(ctx, req); err == nil {
		t.Fatal("admission must fail")
	}
	for _, table := range []string{"harness_inputs", "harness_runs", "budget_roots", "budget_members", "budget_attempts"} {
		var count int
		if err := native.DB().QueryRow("SELECT COUNT(*) FROM " + table).Scan(&count); err != nil || count != 0 {
			t.Fatalf("table %s count=%d err=%v", table, count, err)
		}
	}
	if _, err := native.DB().Exec(`DROP TRIGGER fail_input`); err != nil {
		t.Fatal(err)
	}
	var runID string
	emitFailure := errors.New("connection output failed")
	s.Engine = testEngine(func(ctx context.Context, req harness.RunRequest, _ harness.EventHandler, _ harness.PermissionHandler) (harness.RunResult, error) {
		runID = req.RunID
		scope, ok := budget.ScopeFromContext(ctx)
		if !ok || scope.RootBudgetID != req.RunID || scope != foregroundBudgetScope(req) {
			t.Fatalf("scope=%+v request=%+v", scope, req)
		}
		var count int
		if err := native.DB().QueryRow(`SELECT COUNT(*) FROM harness_inputs WHERE run_id=?`, req.RunID).Scan(&count); err != nil || count != 1 {
			t.Fatalf("accepted input count=%d err=%v", count, err)
		}
		grant, err := ledger.ReserveModel(ctx, scope, budget.ModelRequest{OperationID: NewID(), Digest: "request", InputTokens: 50, MaxOutputTokens: 100})
		if err != nil {
			t.Fatal(err)
		}
		if first, err := ledger.MarkDispatched(ctx, grant); err != nil || !first {
			t.Fatalf("dispatch=%v %v", first, err)
		}
		if _, err := ledger.Settle(ctx, grant, budget.Settlement{Usage: harness.Usage{InputTokens: 50, OutputTokens: 20, TotalTokens: 70}, Complete: true}); err != nil {
			t.Fatal(err)
		}
		return harness.RunResult{}, emitFailure
	})
	if _, err := s.Run(ctx, "owner", x.ID, req.Input, nil, nil); !errors.Is(err, emitFailure) {
		t.Fatal(err)
	}
	snap, err := ledger.Snapshot(ctx, runID)
	if err != nil || snap.ModelCalls != 1 || snap.SpentTokens != 70 || snap.HeldTokens != 0 {
		t.Fatalf("snapshot=%+v err=%v", snap, err)
	}
	var runStatus, attemptState string
	if err := native.DB().QueryRow(`SELECT r.status,a.state FROM harness_runs r JOIN budget_attempts a ON a.id=r.id WHERE r.id=?`, runID).Scan(&runStatus, &attemptState); err != nil || runStatus != "failed" || attemptState != "ended" {
		t.Fatalf("run=%s attempt=%s err=%v", runStatus, attemptState, err)
	}

	// Terminal transaction failure must roll back the budget end together with
	// business state; it must not erase charges already settled independently.
	req.RunID, req.InputID = NewID(), NewID()
	req.RootBudgetID = req.RunID
	if err := s.Store.BeginRun(ctx, req); err != nil {
		t.Fatal(err)
	}
	if _, err := native.DB().Exec(`CREATE TRIGGER fail_terminal BEFORE UPDATE ON harness_runs BEGIN SELECT RAISE(ABORT,'terminal failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.Finish(ctx, req.RunID, "end_turn", nil, foregroundBudgetScope(req)); err == nil {
		t.Fatal("terminal should fail")
	}
	if err := native.DB().QueryRow(`SELECT r.status,a.state FROM harness_runs r JOIN budget_attempts a ON a.id=r.id WHERE r.id=?`, req.RunID).Scan(&runStatus, &attemptState); err != nil || runStatus != "running" || attemptState != "active" {
		t.Fatalf("rolled back run=%s attempt=%s err=%v", runStatus, attemptState, err)
	}
	if _, err := native.DB().Exec(`DROP TRIGGER fail_terminal`); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.ReconcileInterrupted(ctx); err != nil {
		t.Fatal(err)
	}
	snap, err = ledger.Snapshot(ctx, req.RunID)
	if err != nil || snap.BlockedReason != "unknown" {
		t.Fatalf("restart snapshot=%+v err=%v", snap, err)
	}
}

func TestRuntimeBudgetHeartbeatCoversCleanupAfterLimit(t *testing.T) {
	// Advance ledger time only on heartbeats. A slow SQLite transaction on a
	// busy runner must not consume the lease before the first tick.
	const lease = 1800 * time.Millisecond
	start := time.Now()
	var beats atomic.Int64
	renewed := make(chan struct{})
	s, _, ledger, x := budgetService(t, harness.BudgetLimits{Timeout: time.Second}, budget.Config{
		LeaseDuration: lease,
		Now:           func() time.Time { return start.Add(time.Duration(beats.Load()) * (2 * lease / 3)) },
		CheckHeartbeatTx: func(context.Context, *sql.Tx, budget.Scope) error {
			// The second tick exhausts the budget. The third must renew the
			// cleanup lease or finalization at two lease durations will fail.
			if beats.Add(1) == 3 {
				close(renewed)
			}
			return nil
		},
	})
	var runID string
	s.Engine = testEngine(func(ctx context.Context, req harness.RunRequest, _ harness.EventHandler, _ harness.PermissionHandler) (harness.RunResult, error) {
		runID = req.RunID
		select {
		case <-ctx.Done():
		case <-time.After(10 * time.Second):
			t.Fatal("budget heartbeat did not cancel")
		}
		select {
		case <-renewed:
		case <-time.After(10 * time.Second):
			t.Fatal("budget heartbeat stopped during cleanup")
		}
		return harness.RunResult{}, ctx.Err()
	})
	result, err := s.Run(context.Background(), "owner", x.ID, []harness.Content{{Type: "text", Text: "question"}}, nil, nil)
	if err != nil || result.StopReason != "cancelled" || result.Limit != "time" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	snap, err := ledger.Snapshot(context.Background(), runID)
	if err != nil || snap.BlockedReason != "time" || snap.Elapsed < 2*lease {
		t.Fatalf("snapshot=%+v err=%v", snap, err)
	}
}

func TestRuntimePreservesHeartbeatPersistenceFailure(t *testing.T) {
	s, native, _, x := budgetService(t, harness.BudgetLimits{}, budget.Config{LeaseDuration: time.Second})
	s.Engine = testEngine(func(ctx context.Context, _ harness.RunRequest, _ harness.EventHandler, _ harness.PermissionHandler) (harness.RunResult, error) {
		if _, err := native.DB().Exec(`CREATE TRIGGER fail_heartbeat BEFORE UPDATE ON budget_roots BEGIN SELECT RAISE(ABORT,'heartbeat failure'); END`); err != nil {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(4 * time.Second):
			t.Fatal("persistence failure did not cancel")
		}
		if _, err := native.DB().Exec(`DROP TRIGGER fail_heartbeat`); err != nil {
			t.Fatal(err)
		}
		return harness.RunResult{}, ctx.Err()
	})
	_, err := s.Run(context.Background(), "owner", x.ID, []harness.Content{{Type: "text", Text: "question"}}, nil, nil)
	var persistence *budget.PersistenceError
	if !errors.As(err, &persistence) {
		t.Fatalf("persistence error was lost: %v", err)
	}
	if cancellationOnly(&budget.PersistenceError{Operation: "test", Err: context.Canceled}) {
		t.Fatal("SQL cancellation became normal cancellation")
	}
}

func TestRuntimeBudgetStopProbeContentionDoesNotCancelRun(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	s, native, ledger, session := budgetService(t, harness.BudgetLimits{}, budget.Config{})
	if _, err := agents.NewController(native.DB()); err != nil {
		t.Fatal(err)
	}
	req := harness.RunRequest{Session: session, RunID: NewID(), InputID: NewID(), Input: []harness.Content{{Type: "text", Text: "question"}}}
	req.RootBudgetID = req.RunID
	if err := s.Store.BeginRun(ctx, req); err != nil {
		t.Fatal(err)
	}
	// SQLite has one shared connection. Holding it reproduces a slow business
	// transaction without relying on CPU load or changing production deadlines.
	conn, err := native.DB().Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	initialWaits := native.DB().Stats().WaitCount
	runCtx, stop := keepBudgetAlive(ctx, ledger, foregroundBudgetScope(req))
	defer func() {
		conn.Close()
		if err := stop(); err != nil {
			t.Error(err)
		}
	}()
	// A second pool wait proves the first stop probe expired and was retried.
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for native.DB().Stats().WaitCount < initialWaits+2 {
		select {
		case <-runCtx.Done():
			t.Fatalf("database contention cancelled a healthy run: %v", context.Cause(runCtx))
		case <-tick.C:
		}
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := native.DB().ExecContext(ctx, `INSERT INTO harness_task_tree_stops(root_id,node_id,created_at) VALUES(?,'',?)`, req.RootBudgetID, timestamp()); err != nil {
		t.Fatal(err)
	}
	// Retrying a timed-out read must still observe a real durable cancellation.
	<-runCtx.Done()
	if !errors.Is(context.Cause(runCtx), harness.ErrTaskTreeStopped) {
		t.Fatalf("durable root stop was not observed: %v", context.Cause(runCtx))
	}
}

func TestRuntimeBudgetStopProbePreservesDatabaseFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	_, native, ledger, _ := budgetService(t, harness.BudgetLimits{}, budget.Config{})
	runCtx, stop := keepBudgetAlive(ctx, ledger, budget.Scope{RootBudgetID: "fixture-root"})
	defer stop()
	if err := native.DB().Close(); err != nil {
		t.Fatal(err)
	}
	<-runCtx.Done()
	if ctx.Err() != nil || context.Cause(runCtx) == nil {
		t.Fatalf("database failure did not cancel the run: %v", context.Cause(runCtx))
	}
	if err := stop(); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("database failure was hidden: %v", err)
	}
}
