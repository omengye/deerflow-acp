package runtime

import (
	"context"
	"database/sql"
	"slices"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
)

// PendingPermissionArguments recovers only the exact bytes already bound to
// the live intent. It does not resolve or consume a grant. The runner must
// still call ResolvePermission and commit tool_execute before dispatch.
func (a *executionAttempt) PendingPermissionArguments(ctx context.Context, target interaction.PermissionResume, call harness.PermissionRequest) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	grant, ok := a.grants[call.ToolCallID]
	if !ok || grant.ID == "" || grant.ID != target.GrantID || grant.IntentID != target.IntentID || grant.IntentVersion != target.IntentVersion {
		return nil, harness.ErrExecutionConflict
	}
	return matchingPermissionArguments(a.requests[call.ToolCallID], target, call)
}

func (a *BackgroundInteractionAttempt) PendingPermissionArguments(ctx context.Context, target interaction.PermissionResume, call harness.PermissionRequest) ([]byte, error) {
	var args []byte
	err := withExecutionTransaction(ctx, a.store.store, func(tx *sql.Tx) error {
		if err := a.check(ctx, tx, false); err != nil {
			return err
		}
		known := false
		for _, saved := range a.targets {
			if saved.GrantID == target.GrantID && saved.IntentID == target.IntentID && saved.IntentVersion == target.IntentVersion {
				known = true
				break
			}
		}
		if !known || target.GrantID == "" {
			return harness.ErrExecutionConflict
		}
		p, version, state, err := readBackgroundIntent(ctx, tx, a.scope.Binding.TaskID, target.IntentID)
		if err != nil {
			return err
		}
		if version != target.IntentVersion || state != "pending" {
			return harness.ErrExecutionConflict
		}
		args, err = matchingPermissionArguments(p, target, call)
		return err
	})
	return args, err
}

func matchingPermissionArguments(saved harness.PermissionRequest, target interaction.PermissionResume, call harness.PermissionRequest) ([]byte, error) {
	if target.IntentID == "" || target.IntentVersion < 1 || saved.ID != target.IntentID ||
		saved.SessionID != call.SessionID || saved.RunID != call.RunID || saved.ConfigVersion != call.ConfigVersion ||
		saved.ToolCallID != call.ToolCallID || saved.ToolName != call.ToolName {
		return nil, harness.ErrExecutionConflict
	}
	return slices.Clone(saved.Arguments), nil
}
