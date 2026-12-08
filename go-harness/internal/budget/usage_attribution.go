package budget

import (
	"context"
	"database/sql"
	"errors"
)

// UsageOwner is a trusted host attribution, independent from quota authority.
// Empty InvocationID identifies lead work. Known=false leaves historical or
// external-engine work unattributed instead of guessing its logical role.
type UsageOwner struct {
	InvocationID string
	Known        bool
}

func migrateUsageAttribution(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`CREATE TABLE IF NOT EXISTS budget_operation_owners(
 operation_id TEXT PRIMARY KEY REFERENCES budget_reservations(id) ON DELETE CASCADE,
 root_id TEXT NOT NULL REFERENCES budget_roots(id),invocation_id TEXT NOT NULL,admission_revision INTEGER NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS budget_operation_owner_role ON budget_operation_owners(root_id,invocation_id,operation_id);
CREATE TABLE IF NOT EXISTS budget_invocation_context(
 root_id TEXT NOT NULL REFERENCES budget_roots(id) ON DELETE CASCADE, invocation_id TEXT NOT NULL,
 admission_revision INTEGER NOT NULL, input_tokens INTEGER NOT NULL, output_tokens INTEGER NOT NULL,
 window_tokens INTEGER NOT NULL, PRIMARY KEY(root_id,invocation_id));`)
	if err != nil {
		return err
	}
	var hasRevision bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_info('budget_operation_owners') WHERE name='admission_revision')`).Scan(&hasRevision); err != nil {
		return err
	}
	if !hasRevision {
		if _, err = tx.Exec(`ALTER TABLE budget_operation_owners ADD COLUMN admission_revision INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (l *Ledger) recordUsageOwnerTx(ctx context.Context, tx *sql.Tx, grant Reservation, parent string, admissionRevision int64) error {
	if l.config.UsageOwnerTx == nil {
		return nil
	}
	owner, err := l.config.UsageOwnerTx(ctx, tx, grant.Scope)
	if err != nil {
		return err
	}
	if !owner.Known {
		return nil
	}
	if parent != "" {
		var root, invocation string
		err = tx.QueryRowContext(ctx, `SELECT root_id,invocation_id FROM budget_operation_owners WHERE operation_id=?`, parent).Scan(&root, &invocation)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil && (root != grant.Scope.RootBudgetID || invocation != owner.InvocationID) {
			return ErrConflict
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO budget_operation_owners(operation_id,root_id,invocation_id,admission_revision) VALUES(?,?,?,?)`, grant.OperationID, grant.Scope.RootBudgetID, owner.InvocationID, admissionRevision)
	return err
}

func recordInvocationContextTx(ctx context.Context, tx *sql.Tx, grant Reservation, s Settlement) error {
	if s.ContextWindow == nil || !s.Complete || grant.Kind != "model" || s.Usage.Estimated || s.Usage.InputTokens <= 0 {
		return nil
	}
	// Use admission order so an earlier request settling late cannot replace the snapshot.
	_, err := tx.ExecContext(ctx, `INSERT INTO budget_invocation_context(root_id,invocation_id,admission_revision,input_tokens,output_tokens,window_tokens)
 SELECT root_id,invocation_id,admission_revision,?,?,? FROM budget_operation_owners
 WHERE operation_id=? AND root_id=? AND invocation_id<>'' AND admission_revision>0
 ON CONFLICT(root_id,invocation_id) DO UPDATE SET admission_revision=excluded.admission_revision,
 input_tokens=excluded.input_tokens,output_tokens=excluded.output_tokens,window_tokens=excluded.window_tokens
 WHERE excluded.admission_revision>budget_invocation_context.admission_revision`, s.Usage.InputTokens, s.Usage.OutputTokens, *s.ContextWindow, grant.OperationID, grant.Scope.RootBudgetID)
	return err
}
