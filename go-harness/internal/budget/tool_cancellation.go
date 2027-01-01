package budget

import (
	"context"
	"database/sql"
	"errors"
)

// CancelPausedToolTx retires an undispatched admission from a prior waiting
// attempt. ToolCalls remain spent. The caller must verify the role stop and
// permission receipt atomically in this transaction before invoking it.
func (l *Ledger) CancelPausedToolTx(ctx context.Context, tx *sql.Tx, current Scope, operation string) error {
	return cancelPausedToolTx(ctx, tx, current, operation, false)
}

// CancelWaitingToolTx is for terminal cancellation of an idle execution. The
// host must validate its ADK checkpoint and withdraw it in this transaction.
// Unlike subtree cancellation there is no new attempt and no dispatch grant.
func (l *Ledger) CancelWaitingToolTx(ctx context.Context, tx *sql.Tx, waiting Scope, operation string) error {
	var current bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM budget_attempts t
WHERE t.id=? AND t.root_id=? AND t.member_id=? AND t.session_id=? AND t.fence=?
AND t.state='ended' AND t.outcome=?
AND NOT EXISTS(SELECT 1 FROM budget_attempts n WHERE n.member_id=t.member_id AND n.fence>t.fence))`,
		waiting.AttemptID, waiting.RootBudgetID, waiting.MemberID, waiting.SessionID, waiting.Fence, string(OutcomeWaitingInput)).Scan(&current)
	if err != nil {
		return err
	}
	if !current {
		return ErrScope
	}
	return cancelPausedToolTx(ctx, tx, waiting, operation, true)
}

func cancelPausedToolTx(ctx context.Context, tx *sql.Tx, current Scope, operation string, idle bool) error {
	old, _, err := readReservation(ctx, tx, operation)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrScope
	}
	if err != nil {
		return err
	}
	if old.Scope.RootBudgetID != current.RootBudgetID || old.Scope.MemberID != current.MemberID || old.Scope.SessionID != current.SessionID || old.Scope.Fence >= current.Fence && (!idle || old.Scope != current) || old.Kind != "tool" || old.HeldTokens != 0 {
		return ErrScope
	}
	if old.State != "paused" {
		return ErrConflict
	}
	var state, outcome string
	if err = tx.QueryRowContext(ctx, `SELECT state,outcome FROM budget_attempts WHERE id=?`, old.Scope.AttemptID).Scan(&state, &outcome); err != nil {
		return err
	}
	if state != "ended" || outcome != string(OutcomeWaitingInput) {
		return ErrConflict
	}
	_, err = tx.ExecContext(ctx, `UPDATE budget_reservations SET state='cancelled' WHERE id=? AND state='paused'`, operation)
	return err
}
