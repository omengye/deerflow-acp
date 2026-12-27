package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
)

func TestGoalChecksRequireSameRunAndSession(t *testing.T) {
	ctx := context.Background()
	store, _ := newSessionTestStore(t)
	engine := testEngine(func(ctx context.Context, req harness.RunRequest, _ harness.EventHandler, _ harness.PermissionHandler) (harness.RunResult, error) {
		a, err := store.GoalForRun(ctx, req)
		if err != nil || a == nil {
			t.Fatal(err)
		}
		ok := true
		v := harness.GoalEvaluation{Status: "achieved", Reason: "verified", Evidence: []string{"tool:read"}, Checks: []harness.GoalCheck{{ID: "c1", Passed: &ok, Evidence: []string{"tool:read"}}}}
		if err = store.RecordGoalEvaluation(ctx, req, *a, v, "", false); !errors.Is(err, harness.ErrReconciliationRequired) {
			t.Fatal(err)
		}
		r := harness.ToolReceipt{State: harness.ReceiptCompleted, ToolName: "read_file", ArgumentsDigest: "digest"}
		raw, _ := json.Marshal(r)
		if _, err = store.db.ExecContext(ctx, `INSERT INTO harness_tool_receipts(run_id,tool_call_id,session_id,state,version,receipt) VALUES(?,'read',?,?,1,?)`, req.RunID, req.Session.ID, r.State, raw); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 3; i++ {
			q := req
			if i == 1 {
				q.RunID = "other"
			}
			if i == 2 {
				q.Session.ID = "other"
			}
			got, err := store.GoalReceipts(ctx, q)
			if err != nil || (i == 0) != got["read"].CanVerifyGoal() {
				t.Fatal(got, err)
			}
		}
		if err = store.RecordGoalEvaluation(ctx, req, *a, v, "p", false); err != nil {
			t.Fatal(err)
		}
		return harness.RunResult{StopReason: "end_turn"}, nil
	})
	s := NewService(store, engine, "test")
	x, err := s.NewSession(ctx, "owner", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	run := func(text string) error {
		_, err := s.Run(ctx, "owner", x.ID, []harness.Content{{Type: "text", Text: text}}, nil, nil)
		return err
	}
	if err = run("/goal\n" + strings.Repeat("- check\n", 13)); !errors.Is(err, harness.ErrInvalidInput) {
		t.Fatal(err)
	}
	if err = run("/goal\n- inspect"); err != nil {
		t.Fatal(err)
	}
	if err = run("review"); err != nil {
		t.Fatal(err)
	}
	g, err := store.Goal(ctx, x.ID)
	if err != nil || g == nil || g.Status != "achieved" {
		t.Fatal(g, err)
	}
}
func TestBackgroundHandoffBoundToApprovedInstruction(t *testing.T) {
	_, _, _, parent := budgetService(t, harness.BudgetLimits{}, budget.Config{})
	d := &harness.Delegation{Goal: "inspect", Constraints: []string{"no writes"}}
	text, err := d.Instruction("review")
	if err != nil {
		t.Fatal(err)
	}
	spec := BackgroundExecutionSpec{Version: 1, Parent: parent, AgentVersion: "agent-v1", HostPolicy: "host-v1", Input: []harness.Content{{Type: "text", Text: text}}, OriginArguments: `{"instruction":"review","handoff":{"goal":"inspect","constraints":["no writes"]}}`, Extension: []byte("{}")}
	if _, err = spec.Contract(); err != nil {
		t.Fatal(err)
	}
	spec.Input[0].Text = "review"
	if _, err = spec.Contract(); !errors.Is(err, harness.ErrInvalidInput) {
		t.Fatal("constraint stripped", err)
	}
}
