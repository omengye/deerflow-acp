package runtime

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/agents"
	"github.com/omengye/deerflow-acp/go-harness/internal/background"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
)

// The task lease alone does not authorize a nested foreground role. Verify
// the live child and its ancestors again when the grant is consumed.
func checkWorkerChild(ctx context.Context, tx *sql.Tx, b background.Binding, p interaction.PermissionProvenance) error {
	if p.RoleID == "" {
		return nil
	}
	engine, err := RunEngineTx(ctx, tx, b.TaskID)
	if err != nil {
		return err
	}
	if engine.Engine != EngineADK {
		return ErrADKUpgradeRequired
	}
	if p.RootID != b.RootBudgetID || p.OperationID == "" {
		return harness.ErrExecutionConflict
	}
	return agents.CheckForegroundAttemptTx(ctx, tx, p.RootID, p.RoleID)
}

func stagedWorkerWaits(ctx context.Context, tx *sql.Tx, scope background.TaskScope) ([]interaction.TaskWaitBinding, error) {
	var data []byte
	err := tx.QueryRowContext(ctx, `SELECT bindings FROM harness_background_wait_stages WHERE task_id=? AND attempt=?`, scope.Binding.TaskID, scope.Attempt).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var waits []interaction.TaskWaitBinding
	if json.Unmarshal(data, &waits) != nil || len(waits) == 0 {
		return nil, harness.ErrExecutionUnresumable
	}
	if _, err = checkTaskWaits(ctx, tx, scope.Binding, waits); err != nil {
		return nil, err
	}
	return waits, nil
}

// Only a confirmed durable delegation can carry a started receipt over a
// worker transition. Inspect pending evidence in the same write transaction
// during promotion, and the published immutable manifest during re-admission.
func checkWorkerSuspension(ctx context.Context, tx *sql.Tx, scope background.TaskScope) error {
	b := scope.Binding
	var started bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM harness_tool_receipts WHERE session_id=? AND run_id=? AND state='started')`, b.ChildSessionID, b.TaskID).Scan(&started); err != nil {
		return err
	}
	if !started {
		return nil
	}
	engine, err := RunEngineTx(ctx, tx, b.TaskID)
	if err != nil {
		return err
	}
	if engine.Engine != EngineADK {
		return harness.ErrReceiptConflict
	}
	waits, err := stagedWorkerWaits(ctx, tx, scope)
	if err != nil {
		return err
	}
	var interrupts []interaction.ExecutionInterruptBinding
	var data []byte
	err = tx.QueryRowContext(ctx, `SELECT bindings FROM harness_background_interrupt_stages WHERE task_id=? AND attempt=?`, b.TaskID, scope.Attempt).Scan(&data)
	if err == nil {
		if json.Unmarshal(data, &interrupts) != nil || len(interrupts) == 0 {
			return harness.ErrReceiptConflict
		}
		if err = checkBackgroundBindings(ctx, tx, b, interrupts); err != nil {
			return err
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if len(waits)+len(interrupts) > 0 {
		_, err = backgroundDelegationFrontier(ctx, tx, b, interrupts, waits...)
		return err
	}

	var m backgroundPermissionManifest
	var kind string
	err = tx.QueryRowContext(ctx, `SELECT 'approval',payload FROM harness_background_permission_manifests WHERE task_id=? AND state IN ('waiting','approved')
UNION ALL SELECT 'wait',payload FROM harness_background_wait_manifests WHERE task_id=? AND state IN ('waiting','released')`, b.TaskID, b.TaskID).Scan(&kind, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return harness.ErrReceiptConflict
	}
	if err != nil {
		return err
	}
	if kind == "wait" {
		var wm backgroundWaitManifest
		if json.Unmarshal(data, &wm) != nil {
			return harness.ErrReceiptConflict
		}
		m = wm.Frontier
	} else if json.Unmarshal(data, &m) != nil {
		return harness.ErrReceiptConflict
	}
	if m.Version != 1 || m.Binding != b || m.Attempt != scope.Attempt && m.Attempt+1 != scope.Attempt || len(m.Waits)+len(m.Interrupts) == 0 {
		return harness.ErrReceiptConflict
	}
	frontier, err := backgroundDelegationFrontier(ctx, tx, b, m.Interrupts, m.Waits...)
	if err != nil {
		return err
	}
	if frontier != m.ReceiptFrontier {
		return harness.ErrReceiptConflict
	}
	return nil
}
