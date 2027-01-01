package budget

import (
	"database/sql"
	"errors"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestCancelWaitingToolRequiresLatestEndedWait(t *testing.T) {
	ctx := t.Context()
	l, _, first := budgetFixture(t, harness.BudgetLimits{MaxToolCalls: 2})
	one := pauseFixtureTool(t, l, first, "parent")
	check := func(scope Scope, op string, idle bool, want error) {
		t.Helper()
		err := l.transaction(ctx, "cancel test", func(tx *sql.Tx) error {
			if idle {
				return l.CancelWaitingToolTx(ctx, tx, scope, op)
			}
			return l.CancelPausedToolTx(ctx, tx, scope, op)
		})
		if !errors.Is(err, want) {
			t.Fatalf("cancel %s with %+v idle=%t: got %v, want %v", op, scope, idle, err, want)
		}
	}
	check(first, one.OperationID, true, ErrScope)
	if err := l.EndAttempt(ctx, first, OutcomeWaitingInput); err != nil {
		t.Fatal(err)
	}
	check(first, one.OperationID, false, ErrScope)
	second := nextToolAttempt(t, l, first)
	two := pauseFixtureTool(t, l, second, "leaf")
	check(first, one.OperationID, true, ErrScope)
	check(second, one.OperationID, true, ErrScope)
	if err := l.EndAttempt(ctx, second, OutcomeWaitingInput); err != nil {
		t.Fatal(err)
	}
	wrong := second
	wrong.SessionID = "other"
	check(wrong, one.OperationID, true, ErrScope)
	check(first, one.OperationID, true, ErrScope)
	check(second, two.OperationID, false, ErrScope)
	check(second, one.OperationID, true, nil)
	check(second, two.OperationID, true, nil)
	check(second, one.OperationID, true, ErrConflict)
	if got := snapshot(t, l, "root"); got.ToolCalls != 2 || got.HeldTokens != 0 {
		t.Fatalf("idle cancellation reset spent calls: %+v", got)
	}
}
