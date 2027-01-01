package runtime

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/agents"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/sessiondb"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
	"google.golang.org/adk/v2/session"
)

func TestADKForegroundReceiptFrontier(t *testing.T) {
	ctx := t.Context()
	f := newExecutionFixtureWithEngine(t, EngineADK)
	controller, err := agents.NewController(f.s.db)
	if err != nil {
		t.Fatal(err)
	}
	issue := func(call, state string) string {
		t.Helper()
		grant, err := f.ledger.ReserveTool(ctx, f.lease.Scope, budget.ToolRequest{OperationID: "operation-" + call, Digest: "task/" + call})
		if err != nil {
			t.Fatal(err)
		}
		e := harness.RunEvent{SessionID: f.req.Session.ID, RunID: f.req.RunID, ToolCallID: call, ToolName: "task", Kind: "tool_start", Status: "pending", Arguments: json.RawMessage(`{"role":"test"}`)}
		if _, err = f.s.Append(ctx, e); err != nil {
			t.Fatal(err)
		}
		e.Kind, e.Status = "tool_execute", "in_progress"
		if _, err = f.s.Append(ctx, e); err != nil {
			t.Fatal(err)
		}
		id := agents.ForegroundRoleID(f.req.RunID, "", call)
		in := agents.Invocation{RootID: f.req.RootBudgetID, ID: id, Depth: 1}
		a, err := controller.BeginForegroundAttempt(ctx, in, agents.ForegroundTask{RunID: f.req.RunID, CallID: call, OperationID: grant.OperationID}, 1, 3, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if err = a.RecordState(ctx, "running", nil); err != nil {
			t.Fatal(err)
		}
		if err = a.Finish(ctx); err != nil {
			t.Fatal(err)
		}
		if err = a.RecordState(ctx, state, nil); err != nil {
			t.Fatal(err)
		}
		if err = f.ledger.PauseTool(ctx, grant); err != nil {
			t.Fatal(err)
		}
		return id
	}
	first := issue("active", "waiting_input")
	check := func(role string, want error) {
		t.Helper()
		mustExecutionTx(t, f, func(tx *sql.Tx) error {
			row, err := readExecution(ctx, tx, f.req.Session.ID, f.req.RunID)
			if err != nil {
				return err
			}
			_, err = checkpointReceiptFrontier(ctx, tx, row, []ExecutionInterruptBinding{{RoleID: role}})
			if !errors.Is(err, want) {
				t.Fatalf("role=%q got=%v want=%v", role, err, want)
			}
			return nil
		})
	}
	check(first, nil)
	check("", harness.ErrReconciliationRequired)
	check("unknown", harness.ErrReconciliationRequired)
	second := issue("complete", "completed")
	check(first, nil)
	check(second, harness.ErrReconciliationRequired)
	if _, err = f.s.db.ExecContext(ctx, `UPDATE budget_reservations SET state='reserved' WHERE id='operation-active'`); err != nil {
		t.Fatal(err)
	}
	check(first, harness.ErrReconciliationRequired)
	if _, err = f.s.db.ExecContext(ctx, `UPDATE budget_reservations SET state='paused' WHERE id='operation-active'`); err != nil {
		t.Fatal(err)
	}
	third := issue("unbound", "waiting_input")
	check(first, harness.ErrReconciliationRequired)
	check(third, harness.ErrReconciliationRequired)
}

func TestADKForegroundSessionOwnershipAndDeletion(t *testing.T) {
	ctx := t.Context()
	f := newExecutionFixtureWithEngine(t, EngineADK)
	svc, err := sessiondb.New(f.s.db)
	if err != nil {
		t.Fatal(err)
	}
	controller, err := agents.NewController(f.s.db)
	if err != nil {
		t.Fatal(err)
	}
	b := engineOwner(t, f.s, f.req.Session.ID)
	id := agents.ForegroundRoleID(f.req.RunID, "", "call")
	_, err = controller.BeginForegroundAttempt(ctx, agents.Invocation{ID: id, RootID: f.req.RootBudgetID, Depth: 1}, agents.ForegroundTask{RunID: f.req.RunID, CallID: "call", OperationID: "one"}, 1, 2, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	prefix := "df-role:" + b.NativeSessionID + ":"
	owned := prefix + strings.TrimPrefix(id, "role/")
	create := func(user, native string) {
		t.Helper()
		resp, err := svc.Create(ctx, &session.CreateRequest{AppName: b.AppName, UserID: user, SessionID: native})
		if err != nil {
			t.Fatal(err)
		}
		if err = svc.AppendEvent(ctx, resp.Session, nativeText(ctx, "i", "user", "user", "private")); err != nil {
			t.Fatal(err)
		}
	}
	inspect := func(invalid int) {
		t.Helper()
		r, err := f.s.InspectEngineMigration(ctx)
		if err != nil || r.InvalidBindings != invalid || r.ADKSessions != 1 {
			t.Fatalf("migration inventory=%+v err=%v", r, err)
		}
	}
	create(b.UserID, owned)
	inspect(0)
	create("another-user", owned)
	create(b.UserID, prefix+strings.Repeat("c", 64))
	create(b.UserID, prefix+strings.Repeat("g", 64))
	create(b.UserID, "df-role:"+b.NativeSessionID+"-g2:"+strings.Repeat("a", 64))
	inspect(4)
	mustExecutionTx(t, f, func(tx *sql.Tx) error {
		return discardExecutionCheckpointTx(ctx, tx, f.req.RunID)
	})
	inspect(4)
	if n := engineRowCount(t, f.s, `SELECT COUNT(*) FROM events WHERE session_id=? AND user_id=?`, owned, b.UserID); n != 0 {
		t.Fatal("private role events survived")
	}
	if n := engineRowCount(t, f.s, `SELECT COUNT(*) FROM sessions`); n != 5 {
		t.Fatalf("terminal cleanup escaped run, retained=%d", n)
	}
	mustExecutionTx(t, f, func(tx *sql.Tx) error { return deleteNativeSessionsTx(ctx, tx, f.req.Session.ID) })
	if n := engineRowCount(t, f.s, `SELECT COUNT(*) FROM sessions`); n != 3 {
		t.Fatalf("session cleanup crossed scope, retained=%d", n)
	}
	if n := engineRowCount(t, f.s, `SELECT COUNT(*) FROM events`); n != 3 {
		t.Fatalf("session event cleanup crossed scope, retained=%d", n)
	}
}

func TestADKPrivateRoleRetentionAcrossPublication(t *testing.T) {
	for _, publish := range []bool{true, false} {
		name := "discard"
		if publish {
			name = "publish"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			f := newExecutionFixtureWithEngine(t, EngineADK)
			b := engineOwner(t, f.s, f.req.Session.ID)
			db, err := sessiondb.New(f.s.db)
			if err != nil {
				t.Fatal(err)
			}
			controller, err := agents.NewController(f.s.db)
			if err != nil {
				t.Fatal(err)
			}
			roles, err := agents.New(harness.SubagentsConfig{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			spec, err := roles.Resolve("general-purpose", agents.Parent{Model: f.req.Session.Model})
			if err != nil {
				t.Fatal(err)
			}
			start := func(call, parent string, depth int, lease *agents.Attempt) (agents.Invocation, *agents.Attempt) {
				t.Helper()
				in := agents.Invocation{ID: agents.ForegroundRoleID(f.req.RunID, parent, call), RootID: f.req.RootBudgetID, ParentID: parent, Depth: depth, Spec: spec}
				a, err := controller.BeginForegroundAttempt(ctx, in, agents.ForegroundTask{RunID: f.req.RunID, CallID: call, OperationID: "op-" + call, Parent: lease}, 1, 3, time.Minute)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = db.Create(ctx, &session.CreateRequest{AppName: b.AppName, UserID: b.UserID, SessionID: agents.PrivateSessionID(b.NativeSessionID, in.ID)}); err != nil {
					t.Fatal(err)
				}
				return in, a
			}
			root, lease := start("root", "", 1, nil)
			child, childLease := start("receiver", root.ID, 2, lease)
			if err = childLease.Finish(ctx); err != nil {
				t.Fatal(err)
			}
			if err = lease.Finish(ctx); err != nil {
				t.Fatal(err)
			}
			_, sibling := start("unrelated", "", 1, nil)
			if err = sibling.Finish(ctx); err != nil {
				t.Fatal(err)
			}
			mustExecutionTx(t, f, func(tx *sql.Tx) error {
				state := interaction.RoleContext{SessionID: f.req.Session.ID, RunID: f.req.RunID, Invocation: child, Messages: json.RawMessage(`[{"role":"assistant","content":"deliver here"}]`)}
				if err := stageRoleContextTx(ctx, tx, f.lease.Scope, state); err != nil {
					return err
				}
				if err := discardExecutionCheckpointTx(ctx, tx, f.req.RunID); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, "UPDATE harness_executions SET status='completed' WHERE run_id=?", f.req.RunID); err != nil {
					return err
				}
				return settleRoleContextsTx(ctx, tx, f.lease.Scope, publish)
			})
			want := 1
			if publish {
				want += 2
			}
			if n := engineRowCount(t, f.s, "SELECT COUNT(*) FROM sessions"); n != want {
				t.Fatalf("sessions after publication=%d, want %d", n, want)
			}
			r, err := f.s.InspectEngineMigration(ctx)
			if err != nil || r.InvalidBindings != 0 {
				t.Fatalf("inventory=%+v err=%v", r, err)
			}
			mustExecutionTx(t, f, func(tx *sql.Tx) error { return deleteNativeSessionsTx(ctx, tx, f.req.Session.ID) })
			if n := engineRowCount(t, f.s, "SELECT COUNT(*) FROM sessions"); n != 0 {
				t.Fatal("user deletion retained private sessions")
			}
		})
	}
}
