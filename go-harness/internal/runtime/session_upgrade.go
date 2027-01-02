package runtime

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"

	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
)

// ErrADKUpgradeRequired is returned before claiming work from a database that
// has not completed the offline upgrade. Never report user content here.
var ErrADKUpgradeRequired = errors.New("ADK database upgrade required: inspect the offline database and complete migration with the dual-engine release before opening it")

// CheckADKUpgrade runs after taking the process lock, before opening the
// writable database. It never creates the database or applies a migration.
func CheckADKUpgrade(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if path == ":memory:" {
		return nil
	}
	db, err := sqlite.OpenReadOnly(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	empty, err := uninitializedSessionStore(ctx, tx)
	if err != nil || empty {
		return err
	}
	_, err = checkADKUpgradeTx(ctx, tx)
	return err
}

// Settings and skill registration can initialize SQLite before the first
// session. Only the read-only preflight accepts that state. Once the host
// creates its schema, ActivateADKOnly still requires a complete inventory.
func uninitializedSessionStore(ctx context.Context, tx *sql.Tx) (bool, error) {
	tables, err := sessionTables(ctx, tx)
	if err != nil {
		return false, err
	}
	for _, table := range []string{"harness_session_engines", "harness_run_engines", "harness_adk_imports", "sessions", "events", "app_states", "user_states"} {
		if tables[table] {
			return false, nil
		}
	}
	if tables["harness_node_meta"] {
		var initialized bool
		if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM harness_node_meta WHERE key IN ('session_engines_version','adk_only_version'))").Scan(&initialized); err != nil || initialized {
			return false, err
		}
	}
	if tables["eino_schema_migrations"] {
		var version int
		if err = tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(version),0) FROM eino_schema_migrations").Scan(&version); err != nil || version != 1 {
			return false, err
		}
	}
	for _, table := range []string{
		"harness_sessions", "harness_runs", "harness_events", "harness_inputs", "harness_executions",
		"harness_tool_receipts", "harness_approvals", "harness_conversation_turns", "harness_background_bindings",
		"harness_background_specs", "harness_background_child_leases", "harness_background_inbox",
		"eino_background_tasks", "eino_task_events", "eino_task_notifications", "eino_notification_replays",
		"eino_session_events", "eino_checkpoints",
	} {
		if tables[table] {
			var exists bool
			if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM "+table+")").Scan(&exists); err != nil || exists {
				return false, err
			}
		}
	}
	return true, nil
}

// ActivateADKOnly repeats the complete preflight in the same transaction
// that records the handover. The SDK's sqlite.Open starts an immediate write
// transaction. An earlier successful read must never authorize later writes.
func ActivateADKOnly(ctx context.Context, db *sql.DB) error {
	if db == nil {
		return errors.New("missing migration database")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	active, err := checkADKUpgradeTx(ctx, tx)
	if err != nil {
		return err
	}
	if !active {
		if _, err = tx.ExecContext(ctx, "INSERT INTO harness_node_meta(key,value) VALUES('adk_only_version','1')"); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func checkADKUpgradeTx(ctx context.Context, tx *sql.Tx) (bool, error) {
	tables, err := sessionTables(ctx, tx)
	if err != nil {
		return false, err
	}
	// The inspector supports partial inventories of historic releases. The
	// admission gate requires all core tables, even if a count would be zero.
	for _, table := range []string{
		"harness_node_meta", "harness_sessions", "harness_runs", "harness_session_engines",
		"harness_run_engines", "harness_adk_imports", "harness_executions", "harness_approvals",
		"harness_tool_receipts", "eino_schema_migrations", "eino_background_tasks",
		"eino_task_notifications", "eino_session_events", "eino_checkpoints",
	} {
		if !tables[table] {
			return false, fmt.Errorf("%w: missing %s", ErrADKUpgradeRequired, table)
		}
	}
	var valid bool
	if err = tx.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM harness_node_meta WHERE key='node_id' AND value<>'')
		AND EXISTS(SELECT 1 FROM sqlite_master WHERE type='trigger' AND name='harness_bind_run_engine' AND tbl_name='harness_runs')`).Scan(&valid); err != nil {
		return false, err
	}
	if !valid {
		return false, fmt.Errorf("%w: missing node or run binding trigger", ErrADKUpgradeRequired)
	}
	var version string
	err = tx.QueryRowContext(ctx, "SELECT value FROM harness_node_meta WHERE key='adk_only_version'").Scan(&version)
	active := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if active && version != "1" {
		return false, fmt.Errorf("%w: unsupported ADK handover version", ErrADKUpgradeRequired)
	}
	report, err := inspectEngineMigrationTx(ctx, tx)
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrADKUpgradeRequired, err)
	}
	if !active && !report.CanRetireEino {
		return false, fmt.Errorf("%w: database has legacy owners, incomplete bindings or outstanding work", ErrADKUpgradeRequired)
	}
	// After the one-time handover, pending ADK work must be recoverable.
	// Always verify every owner and reject any newly introduced legacy work.
	if report.BindingVersion != 2 || report.InvalidBindings != 0 || report.EinoSessions != report.TerminalLegacyBackgroundSessions ||
		report.OpenLegacyRuns != 0 || report.OpenLegacyExecutions != 0 || report.OpenLegacyTasks != 0 {
		return false, fmt.Errorf("%w: invalid bindings or outstanding legacy work", ErrADKUpgradeRequired)
	}
	return active, nil
}
