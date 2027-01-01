package host

import (
	"context"
	"database/sql"

	"github.com/omengye/deerflow-acp/go-harness/internal/agents"
)

// CheckTaskTreeEffectTx runs in the ledger's existing admission transaction.
// It fences both root calls and role calls without granting any new authority.
func CheckTaskTreeEffectTx(ctx context.Context, tx *sql.Tx, rootID string) error {
	role := ""
	if work, ok := ctx.Value(roleWorkKey{}).(roleWork); ok {
		if work.rootID != rootID {
			return agents.ErrInvocationConflict
		}
		if work.controller.Durable() {
			// Reserve and dispatch are separate transactions. A role may expire
			// or be superseded between them; dispatch checks its own transaction.
			return work.attempt.CheckTx(ctx, tx)
		}
		role = work.id
	}
	return agents.CheckStoppedIfConfigured(ctx, tx, rootID, role)
}
