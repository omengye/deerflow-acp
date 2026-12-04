package runtime

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
)

func interruptedDeletionFixture(t *testing.T) (*executionFixture, *Service) {
	t.Helper()
	ctx := context.Background()
	f := newExecutionFixture(t)
	reservation, err := f.ledger.ReserveModel(ctx, f.lease.Scope, budget.ModelRequest{
		OperationID: NewID(), Digest: "interrupted-model", InputTokens: 100, MaxOutputTokens: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.ledger.MarkDispatched(ctx, reservation); err != nil {
		t.Fatal(err)
	}
	// Joined I/O without final usage conservatively charges the reservation.
	if _, err = f.ledger.Settle(ctx, reservation, budget.Settlement{Complete: false}); err != nil {
		t.Fatal(err)
	}
	mustExecutionTx(t, f, func(tx *sql.Tx) error {
		state, err := f.s.EndExecutionAttemptTx(ctx, tx, f.lease, harness.ExecutionStopDisconnected, "connection closed")
		if err != nil {
			return err
		}
		if state.Status != harness.ExecutionFailed {
			t.Fatalf("interrupted execution is not terminal: %+v", state)
		}
		return f.ledger.EndAttemptTx(ctx, tx, f.lease.Scope, budget.OutcomeInterrupted)
	})
	return f, NewService(f.s, nil, "")
}

func TestExplicitDeleteSettledInterruptedAttempt(t *testing.T) {
	for _, attached := range []bool{false, true} {
		t.Run(map[bool]string{false: "detached", true: "attached"}[attached], func(t *testing.T) {
			ctx := context.Background()
			f, service := interruptedDeletionFixture(t)
			id := f.req.Session.ID
			other, err := f.s.CreateSession(ctx, t.TempDir(), "unrelated")
			if err != nil {
				t.Fatal(err)
			}
			// Automatic archival remains conservative and never alters the ledger.
			tx, err := f.s.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			tables, err := sessionTables(ctx, tx)
			if err == nil {
				err = checkArchiveExecutionTx(ctx, tx, id, tables)
			}
			tx.Rollback()
			if !errors.Is(err, harness.ErrBusy) {
				t.Fatalf("archive accepted interrupted accounting: %v", err)
			}
			snapshot, err := f.ledger.Snapshot(ctx, f.req.RootBudgetID)
			if err != nil || snapshot.HeldTokens != 0 || snapshot.SpentTokens != 200 || snapshot.BlockedReason != "unknown" {
				t.Fatalf("unexpected interrupted ledger: %+v %v", snapshot, err)
			}
			var already bool
			if attached {
				if _, err = service.Coordinator.Attach(id, "owner"); err != nil {
					t.Fatal(err)
				}
				already, err = service.DeleteAttachedSession(ctx, "owner", id)
			} else {
				already, err = service.DeleteSession(ctx, id)
			}
			if err != nil || already {
				t.Fatalf("explicit deletion of settled interrupted history: %v %v", already, err)
			}
			for _, table := range []string{"harness_runs", "harness_executions", "harness_execution_attempts", "budget_roots", "budget_attempts", "budget_reservations"} {
				var count int
				if err = f.s.db.QueryRow(`SELECT count(*) FROM ` + table).Scan(&count); err != nil || count != 0 {
					t.Fatalf("%s retained private state: %d %v", table, count, err)
				}
			}
			if _, err = f.s.Session(ctx, other.ID); err != nil {
				t.Fatalf("unrelated session removed: %v", err)
			}
			if already, err = service.DeleteSession(ctx, id); err != nil || !already {
				t.Fatalf("retry is not idempotent: %v %v", already, err)
			}
		})
	}
}

func TestExplicitDeleteInterruptedAttemptRequiresTerminalEvidence(t *testing.T) {
	for name, query := range map[string]string{
		"active_budget":      `UPDATE budget_attempts SET state='active'`,
		"held_tokens":        `UPDATE budget_roots SET held_tokens=1`,
		"reserved":           `UPDATE budget_reservations SET state='reserved'`,
		"dispatched":         `UPDATE budget_reservations SET state='dispatched'`,
		"unknown_operation":  `UPDATE budget_reservations SET state='unknown'`,
		"missing_attempt":    `DELETE FROM harness_execution_attempts`,
		"unfinished_attempt": `UPDATE harness_execution_attempts SET finished_at=''`,
		"waiting_attempt":    `UPDATE harness_execution_attempts SET status='waiting_input'`,
		"future_attempt":     `UPDATE harness_execution_attempts SET status='future_state'`,
		"wrong_fence":        `UPDATE budget_attempts SET fence=2`,
		"wrong_session":      `UPDATE budget_attempts SET session_id='another-session'`,
		"wrong_execution":    `UPDATE harness_executions SET status='completed'`,
	} {
		t.Run(name, func(t *testing.T) {
			f, service := interruptedDeletionFixture(t)
			if _, err := f.s.db.Exec(query); err != nil {
				t.Fatal(err)
			}
			if _, err := service.DeleteSession(context.Background(), f.req.Session.ID); !errors.Is(err, harness.ErrBusy) {
				t.Fatalf("%s did not block deletion: %v", name, err)
			}
			if _, err := f.s.Session(context.Background(), f.req.Session.ID); err != nil {
				t.Fatalf("blocked deletion lost history: %v", err)
			}
		})
	}
}

func recoverToolForDeletion(t *testing.T, f *executionFixture) *Service {
	t.Helper()
	ctx := t.Context()
	f.pending(t)
	call, err := f.ledger.ReserveTool(ctx, f.lease.Scope, budget.ToolRequest{OperationID: NewID(), Digest: "interrupted-tool"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.ledger.MarkDispatched(ctx, call); err != nil {
		t.Fatal(err)
	}
	// A process exit loses the tool outcome. Startup fences its budget and
	// loading the original session finalizes the interrupted execution.
	if err = f.ledger.ReconcileInterrupted(ctx); err != nil {
		t.Fatal(err)
	}
	f.s.BudgetLedger = f.ledger
	service := NewService(f.s, nil, "")
	if _, err = service.Load(ctx, "desktop", f.req.Session.ID, f.req.Session.CWD, false, nil); err != nil {
		t.Fatal(err)
	}
	return service
}

func TestExplicitDeleteRecoveredToolHistory(t *testing.T) {
	f := newExecutionFixture(t)
	service := recoverToolForDeletion(t, f)
	ctx, id := t.Context(), f.req.Session.ID
	service.Engine = testEngine(func(context.Context, harness.RunRequest, harness.EventHandler, harness.PermissionHandler) (harness.RunResult, error) {
		return harness.RunResult{StopReason: "end_turn"}, nil
	})
	if _, err := service.Run(ctx, "desktop", id, []harness.Content{{Type: "text", Text: "follow-up"}}, nil, nil); err != nil {
		t.Fatal(err)
	}
	var reservation, attempt, outcome string
	if err := f.s.db.QueryRow(`SELECT v.state,x.status,a.outcome FROM budget_reservations v
 JOIN budget_attempts a ON a.id=v.attempt_id JOIN harness_execution_attempts x ON x.id=a.id
 WHERE v.root_id=? AND v.kind='tool'`, f.req.RootBudgetID).Scan(&reservation, &attempt, &outcome); err != nil ||
		reservation != "unknown" || attempt != "interrupted" || outcome != "interrupted" {
		t.Fatalf("recovery evidence: %s %s %s %v", reservation, attempt, outcome, err)
	}
	if already, err := service.DeleteAttachedSession(ctx, "desktop", id); err != nil || already {
		t.Fatalf("delete recovered history: %t %v", already, err)
	}
	if already, err := service.DeleteSession(ctx, id); err != nil || !already {
		t.Fatalf("retry: %t %v", already, err)
	}
}

func TestExplicitDeleteRecoveredToolWithCompletedChild(t *testing.T) {
	f := newExecutionWaitFixture(t)
	f.complete(t)
	service := recoverToolForDeletion(t, f.executionFixture)
	ctx, id := t.Context(), f.req.Session.ID
	if _, err := service.DeleteAttachedSession(ctx, "desktop", id); !errors.Is(err, harness.ErrBusy) {
		t.Fatalf("unacknowledged child notification: %v", err)
	}
	if _, err := f.s.db.Exec(`DELETE FROM eino_task_notifications WHERE task_id=?`, f.child.binding.TaskID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.DeleteAttachedSession(ctx, "desktop", id); err != nil {
		t.Fatalf("terminal child sharing the interrupted foreground budget: %v", err)
	}
}

func TestRefusedToolHistoryDeletePreservesAttachment(t *testing.T) {
	for name, change := range map[string]string{
		"reserved":         `UPDATE budget_reservations SET state='reserved'`,
		"dispatched":       `UPDATE budget_reservations SET state='dispatched'`,
		"model":            `UPDATE budget_reservations SET kind='model'`,
		"unsettled_tokens": `UPDATE budget_reservations SET held_tokens=1`,
		"wrong_scope":      `UPDATE budget_reservations SET fence=fence+1`,
		"wrong_attempt":    `UPDATE harness_executions SET attempt_id='another-attempt'`,
		"unfinished":       `UPDATE harness_execution_attempts SET finished_at=''`,
		"callback_pending": `UPDATE harness_tool_receipts SET state='started'`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newExecutionFixture(t)
			service := recoverToolForDeletion(t, f)
			ctx, id := t.Context(), f.req.Session.ID
			if _, err := f.s.db.Exec(change); err != nil {
				t.Fatal(err)
			}
			expected := harness.ErrBusy
			if name == "callback_pending" {
				expected = harness.ErrReceiptConflict
			}
			if _, err := service.DeleteAttachedSession(ctx, "desktop", id); !errors.Is(err, expected) {
				t.Fatalf("delete: %v", err)
			}
			if _, err := f.s.Session(ctx, id); err != nil {
				t.Fatal(err)
			}
			_, release, err := service.Admit(ctx, "desktop", id)
			if err != nil {
				t.Fatalf("owner lost its attachment after refusing deletion: %v", err)
			}
			release()
		})
	}
}

func TestExplicitDeleteInterruptedSubagentAttemptRecovers(t *testing.T) {
	ctx := t.Context()
	f := newExecutionFixture(t)
	if _, err := f.s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS harness_agent_invocations (id TEXT PRIMARY KEY, root_id TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS harness_agent_attempts (id TEXT PRIMARY KEY, invocation_id TEXT NOT NULL, state TEXT NOT NULL);
INSERT INTO harness_agent_invocations(id,root_id) VALUES('inv-1',?);
INSERT INTO harness_agent_attempts(id,invocation_id,state) VALUES('att-1','inv-1','active');`, f.req.RootBudgetID); err != nil {
		t.Fatal(err)
	}
	service := recoverToolForDeletion(t, f)
	if already, err := service.DeleteAttachedSession(ctx, "desktop", f.req.Session.ID); err != nil || already {
		t.Fatalf("expected interrupted subagent attempt to be reconciled and deletable: already=%t err=%v", already, err)
	}
}
