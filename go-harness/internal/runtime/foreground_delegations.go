package runtime

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/agents"
	"github.com/omengye/deerflow-acp/go-harness/internal/background"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
)

// Only a joined, budget-paused ADK orchestration can remain started over a
// checkpoint. A normal tool with the same exposed name is never sufficient.
type pausedDelegation struct {
	id, parent, state, operation string
	depth                        int
	receipt                      harness.ToolReceipt
}

func pausedDelegations(ctx context.Context, tx *sql.Tx, row executionRow) (map[string]pausedDelegation, error) {
	rows, err := tx.QueryContext(ctx, `SELECT d.invocation_id,i.parent_id,i.depth,s.state,d.operation_id,d.tool_call_id,r.version,r.receipt
FROM harness_foreground_delegations d
JOIN harness_agent_invocations i ON i.id=d.invocation_id AND i.root_id=?
JOIN harness_agent_states s ON s.invocation_id=i.id AND s.root_id=i.root_id
JOIN harness_agent_attempts a ON a.id=s.attempt_id AND a.invocation_id=i.id AND a.state='ended'
JOIN harness_tool_receipts r ON r.run_id=d.run_id AND r.tool_call_id=d.tool_call_id AND r.state='started'
JOIN budget_reservations b ON b.id=d.operation_id AND b.root_id=i.root_id AND b.member_id=d.run_id AND b.session_id=r.session_id
JOIN budget_attempts t ON t.id=b.attempt_id AND t.root_id=b.root_id AND t.member_id=b.member_id AND t.session_id=b.session_id AND t.fence=b.fence
WHERE d.run_id=? AND r.session_id=? AND b.kind='tool' AND b.state='paused' AND b.held_tokens=0
  AND ((t.state='active' AND t.id=? AND t.fence=?) OR (t.state='ended' AND t.outcome='waiting_input' AND t.fence<=?))
  AND NOT EXISTS (SELECT 1 FROM harness_agent_attempts n WHERE n.invocation_id=a.invocation_id AND n.rowid>a.rowid)`, row.RootBudgetID, row.State.RunID, row.State.SessionID, row.State.AttemptID, row.State.Attempt, row.State.Attempt)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]pausedDelegation)
	for rows.Next() {
		var d pausedDelegation
		var call string
		var version int64
		var data []byte
		if err := rows.Scan(&d.id, &d.parent, &d.depth, &d.state, &d.operation, &call, &version, &data); err != nil {
			return nil, err
		}
		r := &d.receipt
		if json.Unmarshal(data, r) != nil || r.ToolName != "task" || r.ToolCallID != call || r.Version != version || r.State != harness.ReceiptStarted ||
			r.SessionID != row.State.SessionID || r.RunID != row.State.RunID || r.ConfigVersion != row.Config.ConfigVersion ||
			d.id != agents.ForegroundRoleID(r.RunID, d.parent, call) || d.depth < 1 || d.depth > 3 || (d.depth == 1) != (d.parent == "") {
			return nil, harness.ErrReconciliationRequired
		}
		out[d.id] = d
	}
	return out, rows.Err()
}

func backgroundDelegationFrontier(ctx context.Context, tx *sql.Tx, binding background.Binding, interrupts []interaction.ExecutionInterruptBinding, waits ...interaction.TaskWaitBinding) (string, error) {
	parent := binding.RoleID()
	nested := false
	for _, b := range interrupts {
		nested = nested || b.RoleID != "" && b.RoleID != parent
	}
	for _, b := range waits {
		nested = nested || b.Wait.RoleID != "" && b.Wait.RoleID != parent
	}
	if !nested {
		return executionReceiptFrontier(ctx, tx, binding.ChildSessionID, binding.TaskID)
	}
	task, err := readBackgroundNativeTask(ctx, tx, binding.TaskID)
	if err != nil {
		return "", err
	}
	scope := background.BudgetScope(background.TaskScope{Binding: binding, Attempt: task.Attempt})
	row := executionRow{State: harness.ExecutionState{SessionID: scope.SessionID, RunID: scope.MemberID, Attempt: scope.Fence, AttemptID: scope.AttemptID}, RootBudgetID: scope.RootBudgetID, Config: harness.Session{ConfigVersion: binding.ConfigVersion}}
	bindings := make([]ExecutionInterruptBinding, len(interrupts))
	for i, b := range interrupts {
		bindings[i] = ExecutionInterruptBinding{RoleID: b.RoleID}
	}
	return scopedReceiptFrontier(ctx, tx, row, parent, binding.TaskDepth(), bindings, waits)
}

func checkpointReceiptFrontier(ctx context.Context, tx *sql.Tx, row executionRow, interrupts []ExecutionInterruptBinding, waits ...interaction.TaskWaitBinding) (string, error) {
	parent, depth := "", 0
	if row.SourceKind == backgroundNotificationSource {
		source, err := loadContinuationSource(ctx, tx, row)
		if err != nil {
			return "", err
		}
		if source != nil && source.ParentRole != nil && source.ParentRole.Context.Invocation.ID != "" {
			parent = source.ParentRole.Context.Invocation.ID
			depth = source.ParentRole.Context.Invocation.Depth
		}
	}
	return scopedReceiptFrontier(ctx, tx, row, parent, depth, interrupts, waits)
}

func scopedReceiptFrontier(ctx context.Context, tx *sql.Tx, row executionRow, parent string, depth int, interrupts []ExecutionInterruptBinding, waits []interaction.TaskWaitBinding) (string, error) {
	roles := make(map[string]bool)
	for _, b := range interrupts {
		if b.RoleID != "" && b.RoleID != parent {
			roles[b.RoleID] = true
		}
	}
	for _, b := range waits {
		if b.Wait.RoleID != "" && b.Wait.RoleID != parent {
			roles[b.Wait.RoleID] = true
		}
	}
	if len(roles) == 0 {
		return executionReceiptFrontier(ctx, tx, row.State.SessionID, row.State.RunID)
	}
	engine, err := RunEngineTx(ctx, tx, row.State.RunID)
	if err != nil {
		return "", err
	}
	if engine.Engine != EngineADK {
		return executionReceiptFrontier(ctx, tx, row.State.SessionID, row.State.RunID)
	}
	paused, err := pausedDelegations(ctx, tx, row)
	if err != nil {
		return "", err
	}
	calls, batches := make(map[string]bool), make(map[string]bool)
	depthOf := func(id string) int {
		if id == parent {
			return depth
		}
		return paused[id].depth
	}
	for id := range roles {
		for id != parent {
			d, ok := paused[id]
			if !ok || d.state != "waiting_input" && d.state != "cancelling" || d.depth != depthOf(d.parent)+1 {
				return "", harness.ErrReconciliationRequired
			}
			if d.state == "cancelling" {
				if err = agents.CheckStopped(ctx, tx, row.RootBudgetID, id); !errors.Is(err, agents.ErrStopped) {
					if err != nil {
						return "", err
					}
					return "", harness.ErrReconciliationRequired
				}
			}
			calls[d.receipt.ToolCallID] = true
			batches[d.parent] = true
			id = d.parent
		}
	}
	// ADK requires one response group for parallel calls. Already joined
	// siblings can await delivery, but cannot be admitted a second time.
	for _, d := range paused {
		if (d.state == "completed" || d.state == "cancelled") && batches[d.parent] && d.depth == depthOf(d.parent)+1 {
			if d.state == "cancelled" {
				if err = agents.CheckStopped(ctx, tx, row.RootBudgetID, d.id); !errors.Is(err, agents.ErrStopped) {
					if err != nil {
						return "", err
					}
					return "", harness.ErrReconciliationRequired
				}
			}
			calls[d.receipt.ToolCallID] = true
		}
	}
	return receiptFrontier(ctx, tx, row.State.SessionID, row.State.RunID, calls)
}

// An approval belongs to a leaf. A stop may cover its whole subtree, in
// which case only the highest stopped ancestor returns to its live parent.
func stoppedDelegationRoot(ctx context.Context, tx *sql.Tx, row executionRow, leaf string) (string, error) {
	engine, err := RunEngineTx(ctx, tx, row.State.RunID)
	if err != nil || engine.Engine != EngineADK {
		return leaf, err
	}
	var id string
	err = tx.QueryRowContext(ctx, `WITH RECURSIVE ancestors(id) AS (
SELECT ? UNION SELECT i.parent_id FROM harness_agent_invocations i JOIN ancestors a ON a.id=i.id WHERE i.root_id=? AND i.parent_id<>''
) SELECT i.id FROM ancestors a JOIN harness_agent_invocations i ON a.id=i.id
JOIN harness_foreground_delegations d ON d.invocation_id=i.id AND d.run_id=?
JOIN harness_task_tree_stops s ON s.root_id=i.root_id AND s.node_id=i.id
WHERE i.root_id=? ORDER BY i.depth LIMIT 1`, leaf, row.RootBudgetID, row.State.RunID, row.RootBudgetID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", harness.ErrExecutionConflict
	}
	return id, err
}

func (a *executionAttempt) cancelDescendantDelegations(ctx context.Context, tx *sql.Tx, row executionRow, id string) error {
	engine, err := RunEngineTx(ctx, tx, row.State.RunID)
	if err != nil || engine.Engine != EngineADK {
		return err
	}
	paused, err := pausedDelegations(ctx, tx, row)
	if err != nil {
		return err
	}
	if d, ok := paused[id]; !ok || d.state != "cancelling" && d.state != "waiting_input" {
		return harness.ErrExecutionConflict
	}
	for _, d := range paused {
		if id == d.id {
			continue // The live parent settles this task when it receives the cancellation.
		}
		descendant, err := agents.IsDescendant(ctx, tx, row.RootBudgetID, id, d.id)
		if err != nil {
			return err
		}
		if !descendant {
			continue
		}
		if err = a.service.Store.BudgetLedger.CancelPausedToolTx(ctx, tx, a.lease.Scope, d.operation); err != nil {
			return err
		}
		if err = endCancelledDelegation(ctx, tx, d.receipt); err != nil {
			return err
		}
	}
	return nil
}

func endCancelledDelegation(ctx context.Context, tx *sql.Tx, r harness.ToolReceipt) error {
	r.State, r.FailureCode, r.Error = harness.ReceiptFailed, "cancelled", "delegated task cancelled before result delivery"
	r.UpdatedAt, r.Version = time.Now().UTC(), r.Version+1
	if err := writeReceipt(ctx, tx, r); err != nil {
		return err
	}
	_, err := appendEventTx(ctx, tx, harness.RunEvent{SessionID: r.SessionID, RunID: r.RunID, Kind: "tool_end", ToolCallID: r.ToolCallID, ToolName: r.ToolName, Status: "failed", Content: []harness.Content{{Type: "text", Text: r.Error}}, Receipt: &r})
	return err
}

// Only a matching, fully joined checkpoint certifies that the open task
// receipts represent outstanding result deliveries. If the checkpoint has
// drifted, keep the ordinary conservative cancellation path.
func (s *Store) cancelWaitingDelegations(ctx context.Context, tx *sql.Tx, row executionRow) error {
	if row.State.Status != harness.ExecutionWaitingInput || row.Manifest == nil {
		return nil
	}
	var role bool
	for _, b := range row.Manifest.Interrupts {
		role = role || b.RoleID != ""
	}
	for _, b := range row.Manifest.TaskWaits {
		role = role || b.Wait.RoleID != ""
	}
	if !role {
		return nil
	}
	engine, err := RunEngineTx(ctx, tx, row.State.RunID)
	if err != nil || engine.Engine != EngineADK {
		return err
	}
	if err = validateExecutionManifest(ctx, tx, row); err != nil {
		if errors.Is(err, harness.ErrExecutionUnresumable) || errors.Is(err, harness.ErrReconciliationRequired) || errors.Is(err, harness.ErrExecutionConflict) {
			return nil
		}
		return err
	}
	paused, err := pausedDelegations(ctx, tx, row)
	if err != nil {
		return err
	}
	scope := budget.Scope{RootBudgetID: row.RootBudgetID, MemberID: row.State.RunID, SessionID: row.State.SessionID, AttemptID: row.State.AttemptID, Fence: row.State.Attempt}
	for _, d := range paused {
		if err = s.BudgetLedger.CancelWaitingToolTx(ctx, tx, scope, d.operation); err != nil {
			return err
		}
		if err = endCancelledDelegation(ctx, tx, d.receipt); err != nil {
			return err
		}
	}
	for _, b := range row.Manifest.Interrupts {
		if b.RoleID == "" {
			continue
		}
		p, err := readIntentRole(ctx, tx, row.RootBudgetID, b.IntentID)
		if err != nil {
			return err
		}
		if err = s.BudgetLedger.CancelWaitingToolTx(ctx, tx, scope, p.OperationID); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE harness_agent_states SET state='cancelled',version=version+1,updated_at=?
WHERE root_id=? AND state IN ('waiting_input','cancelling') AND invocation_id IN
(SELECT invocation_id FROM harness_foreground_delegations WHERE run_id=?)`, timestamp(), row.RootBudgetID, row.State.RunID)
	return err
}
