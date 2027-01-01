package runtime

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/omengye/deerflow-acp/go-harness/internal/agents"
)

// EngineMigrationReport is an inventory, never permission to change owners.
// It contains no prompts, credentials, checkpoint bytes or task payloads.
// Legacy totals include terminal records. Open counts use terminal allowlists
// so that an unrecognized state always blocks retirement.
type EngineMigrationReport struct {
	BindingVersion       int `json:"bindingVersion"`
	EinoSessions         int `json:"einoSessions"`
	ADKSessions          int `json:"adkSessions"`
	ImportedSessions     int `json:"importedSessions"`
	RevertedImports      int `json:"revertedImports"`
	ADKGenerations       int `json:"adkGenerations"`
	LegacyRuns           int `json:"legacyRuns"`
	OpenLegacyRuns       int `json:"openLegacyRuns"`
	LegacyExecutions     int `json:"legacyExecutions"`
	OpenLegacyExecutions int `json:"openLegacyExecutions"`
	LegacyTasks          int `json:"legacyTasks"`
	OpenLegacyTasks      int `json:"openLegacyTasks"`
	// The Eino task manager still serves both engines. Its task leases and
	// the host's child-session leases must both be released before retirement.
	OpenManagerTasks      int `json:"openManagerTasks"`
	BackgroundChildLeases int `json:"backgroundChildLeases"`
	PendingNotifications  int `json:"pendingNotifications"`
	UnhandledInbox        int `json:"unhandledInbox"`
	PendingContinuations  int `json:"pendingContinuations"`
	PendingApprovals      int `json:"pendingApprovals"`
	UnsettledReceipts     int `json:"unsettledReceipts"`
	InvalidBindings       int `json:"invalidBindings"`
	// A candidate still requires an exclusive preflight before any reversal.
	RollbackCandidates int  `json:"rollbackCandidates"`
	CanRetireEino      bool `json:"canRetireEino"`
	CanUseEinoOnly     bool `json:"canUseEinoOnly"`
}

func (s *Store) InspectEngineMigration(ctx context.Context) (EngineMigrationReport, error) {
	return InspectEngineMigration(ctx, s.db)
}

// InspectEngineMigration also works on a read-only pre-upgrade snapshot. It
// never opens a Store, migrates tables, claims work or decodes user content.
func InspectEngineMigration(ctx context.Context, db *sql.DB) (EngineMigrationReport, error) {
	var report EngineMigrationReport
	if db == nil {
		return report, errors.New("missing migration database")
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return report, err
	}
	defer tx.Rollback()
	return inspectEngineMigrationTx(ctx, tx)
}

func inspectEngineMigrationTx(ctx context.Context, tx *sql.Tx) (EngineMigrationReport, error) {
	var report EngineMigrationReport
	tables, err := sessionTables(ctx, tx)
	if err != nil {
		return report, err
	}
	if !tables["harness_sessions"] || !tables["harness_runs"] {
		return report, errors.New("missing harness session or run table")
	}
	if tables["eino_schema_migrations"] {
		var version int
		if err = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(version),0) FROM eino_schema_migrations`).Scan(&version); err != nil {
			return report, err
		}
		if version != 1 {
			return report, fmt.Errorf("unsupported legacy schema version %d", version)
		}
	}
	if tables["harness_node_meta"] {
		var version string
		err = tx.QueryRowContext(ctx, `SELECT value FROM harness_node_meta WHERE key='session_engines_version'`).Scan(&version)
		if err == nil {
			if version != "1" && version != "2" {
				return report, errors.New("unsupported engine binding schema")
			}
			report.BindingVersion = 1
			if version == "2" {
				report.BindingVersion = 2
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return report, err
		}
	}
	for _, name := range []string{"harness_session_engines", "harness_run_engines"} {
		if tables[name] != (report.BindingVersion > 0) {
			return report, errors.New("incomplete engine binding schema")
		}
	}
	if report.BindingVersion == 2 && !tables["harness_adk_imports"] || report.BindingVersion == 0 && tables["harness_adk_imports"] {
		return report, errors.New("incomplete import schema")
	}
	for _, name := range []string{"events", "user_states", "app_states"} {
		if tables[name] != tables["sessions"] {
			return report, errors.New("incomplete ADK session schema")
		}
	}

	// Only an explicitly terminal task with a cleared lease is closed.
	const openTask = "h.status IS NULL OR h.status NOT IN ('completed','failed','canceled') OR h.lease_expires_at IS NOT 0"

	// Optional subsystems were added in different versions. Only query a
	// table when it exists; reject column or version mismatches explicitly.
	for _, item := range []struct {
		table, query string
		count        *int
	}{
		{"eino_background_tasks", "SELECT COUNT(*) FROM eino_background_tasks h WHERE " + openTask, &report.OpenManagerTasks},
		{"harness_background_child_leases", "SELECT COUNT(*) FROM harness_background_child_leases", &report.BackgroundChildLeases},
		{"eino_task_notifications", "SELECT COUNT(*) FROM eino_task_notifications", &report.PendingNotifications},
		{"harness_background_inbox", "SELECT COUNT(*) FROM harness_background_inbox WHERE handled=0", &report.UnhandledInbox},
		{"harness_approvals", "SELECT COUNT(*) FROM harness_approvals WHERE decision='pending'", &report.PendingApprovals},
		{"harness_tool_receipts", "SELECT COUNT(*) FROM harness_tool_receipts WHERE state IN ('pending','started','uncertain')", &report.UnsettledReceipts},
	} {
		if tables[item.table] {
			if err = tx.QueryRowContext(ctx, item.query).Scan(item.count); err != nil {
				return report, err
			}
		}
	}
	if tables["harness_background_inbox"] {
		if err = inspectPendingContinuations(ctx, tx, tables, &report); err != nil {
			return report, err
		}
	}
	if report.BindingVersion == 0 {
		// This is only a count of the old schema, never a routing fallback.
		if tables["sessions"] {
			return report, errors.New("unversioned ADK storage")
		}
		if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM harness_sessions`).Scan(&report.EinoSessions); err != nil {
			return report, err
		}
	} else {
		if err = inspectEngineOwners(ctx, tx, tables, &report); err != nil {
			return report, err
		}
	}

	for _, item := range []struct {
		table, key, condition string
		total, open           *int
	}{
		{"harness_runs", "h.id", "h.status NOT IN ('completed','failed','cancelled')", &report.LegacyRuns, &report.OpenLegacyRuns},
		{"harness_executions", "h.run_id", "h.status NOT IN ('completed','failed','cancelled')", &report.LegacyExecutions, &report.OpenLegacyExecutions},
		{"eino_background_tasks", "h.id", openTask, &report.LegacyTasks, &report.OpenLegacyTasks},
	} {
		if !tables[item.table] {
			continue
		}
		query := "SELECT COUNT(*),COUNT(*) FILTER (WHERE " + item.condition + ") FROM " + item.table + " h"
		if report.BindingVersion > 0 {
			query += ` LEFT JOIN harness_run_engines r ON r.run_id=` + item.key + `
                LEFT JOIN harness_session_engines b ON b.session_id=r.session_id AND b.generation=r.generation
                WHERE b.engine='eino'`
			if item.table != "harness_runs" {
				var missing int
				if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+item.table+` h LEFT JOIN harness_runs r ON r.id=`+item.key+` WHERE r.id IS NULL`).Scan(&missing); err != nil {
					return report, err
				}
				report.InvalidBindings += missing
			}
		}
		if err = tx.QueryRowContext(ctx, query).Scan(item.total, item.open); err != nil {
			return report, err
		}
	}
	report.CanUseEinoOnly = report.InvalidBindings == 0 && report.ADKGenerations == 0
	report.CanRetireEino = report.BindingVersion == 2 && report.InvalidBindings == 0 && report.EinoSessions == 0 &&
		report.OpenLegacyRuns+report.OpenLegacyExecutions == 0 &&
		report.OpenManagerTasks == 0 && report.BackgroundChildLeases == 0 && report.PendingContinuations == 0 &&
		report.PendingNotifications+report.UnhandledInbox+report.PendingApprovals+report.UnsettledReceipts == 0
	return report, nil
}

// nextAutomaticNotification scans the inbox independently of UI acknowledgement.
// Count all sessions and future retries too. Old snapshots may lack individual
// source or work tables, so exclude only notifications known to be settled.
func inspectPendingContinuations(ctx context.Context, tx *sql.Tx, tables map[string]bool, r *EngineMigrationReport) error {
	query := `SELECT COUNT(*) FROM harness_background_inbox i WHERE 1`
	if tables["harness_continuation_sources"] {
		query += ` AND NOT EXISTS (
			SELECT 1 FROM harness_continuation_sources c WHERE c.notification_id=i.notification_id
			AND c.parent_session_id=i.parent_session_id AND c.task_id=i.task_id AND c.run_id<>'')`
	}
	if tables["harness_background_continuation_sources"] {
		// Here task_id is the new continuation, not the task that notified us.
		query += ` AND NOT EXISTS (
			SELECT 1 FROM harness_background_continuation_sources b
			WHERE b.notification_id=i.notification_id AND b.task_id<>'')`
	}
	if tables["harness_notification_work"] {
		// An admitted marker without a committed source, blocked work and
		// unknown states require inspection. No task payload is needed.
		query += ` AND NOT EXISTS (
			SELECT 1 FROM harness_notification_work w WHERE w.notification_id=i.notification_id
			AND w.session_id=i.parent_session_id AND w.task_id=i.task_id
			AND (w.state IN ('consumed','ignored','disabled','stopped','limit_reached','budget_capped')`
		if tables["harness_background_tree"] {
			// Only a background parent can retry waiting_parent automatically.
			query += ` OR (w.state='waiting_parent' AND EXISTS (
				SELECT 1 FROM harness_background_tree t WHERE t.task_id=i.task_id
				AND t.parent_task_id='' AND t.root_session_id=i.parent_session_id))`
		}
		query += `))`
	}
	return tx.QueryRowContext(ctx, query).Scan(&r.PendingContinuations)
}

func inspectEngineOwners(ctx context.Context, tx *sql.Tx, tables map[string]bool, r *EngineMigrationReport) error {
	err := tx.QueryRowContext(ctx, `SELECT
        COUNT(*) FILTER (WHERE engine='eino' AND active=1),
        COUNT(*) FILTER (WHERE engine='adk' AND active=1),
        COUNT(*) FILTER (WHERE engine='adk')
        FROM harness_session_engines`).Scan(&r.EinoSessions, &r.ADKSessions, &r.ADKGenerations)
	if err != nil {
		return err
	}
	if r.BindingVersion == 2 {
		if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FILTER(WHERE reverted=0),COUNT(*) FILTER(WHERE reverted=1) FROM harness_adk_imports`).Scan(&r.ImportedSessions, &r.RevertedImports); err != nil {
			return err
		}
	} else if tables["harness_adk_imports"] {
		if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM harness_adk_imports`).Scan(&r.ImportedSessions); err != nil {
			return err
		}
	}
	var invalid int
	for _, q := range []string{
		`SELECT COUNT(*) FROM harness_sessions s WHERE
          (SELECT COUNT(*) FROM harness_session_engines b WHERE b.session_id=s.id AND active=1)<>1`,
		`SELECT COUNT(*) FROM harness_run_engines r LEFT JOIN harness_runs h ON h.id=r.run_id
          WHERE h.id IS NULL`,
		`SELECT COUNT(*) FROM harness_runs h LEFT JOIN harness_run_engines r ON r.run_id=h.id
          LEFT JOIN harness_session_engines b ON b.session_id=h.session_id AND b.generation=r.generation
          WHERE h.session_id<>r.session_id OR b.engine IS NULL OR
          (h.status NOT IN ('completed','failed','cancelled') AND b.active<>1)`,
		`SELECT COUNT(*) FROM harness_session_engines b LEFT JOIN harness_sessions s ON s.id=b.session_id
          WHERE s.id IS NULL OR b.engine NOT IN ('adk','eino') OR b.generation<1
          OR (b.engine='eino' AND (b.generation<>1 OR b.app_name<>'' OR b.user_id<>'' OR b.native_session_id<>s.id))
          OR (b.engine='adk' AND (b.app_name<>'deerflow' OR b.user_id<>COALESCE((SELECT value FROM harness_node_meta WHERE key='node_id'),'')
            OR b.user_id='' OR b.native_session_id<>CASE WHEN b.generation=1 THEN s.id ELSE s.id||'-g'||b.generation END))`,
	} {
		if err = tx.QueryRowContext(ctx, q).Scan(&invalid); err != nil {
			return err
		}
		r.InvalidBindings += invalid
	}
	if !tables["sessions"] {
		if r.ADKGenerations != 0 {
			return errors.New("missing native ADK session storage")
		}
		return nil
	}
	if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM harness_session_engines b LEFT JOIN sessions s
         ON s.app_name=b.app_name AND s.user_id=b.user_id AND s.id=b.native_session_id
         WHERE b.engine='adk' AND s.id IS NULL`).Scan(&invalid); err != nil {
		return err
	}
	r.InvalidBindings += invalid
	if err = inspectPrivateRoleOwners(ctx, tx, tables, r); err != nil {
		return err
	}
	if r.BindingVersion != 2 || r.InvalidBindings != 0 || !tables["eino_session_events"] || !tables["harness_approvals"] {
		return nil
	}
	// A new admission alone rules out automated rollback, even when the
	// runner has not appended a user event. A rewind changes the generation.
	return tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM harness_adk_imports m
        JOIN harness_session_engines b ON b.session_id=m.session_id AND b.generation=m.generation AND b.active=1
        JOIN sessions s ON s.app_name=b.app_name AND s.user_id=b.user_id AND s.id=b.native_session_id
        WHERE m.reverted=0 AND m.snapshot_digest<>'' AND b.engine='adk'
        AND NOT EXISTS (SELECT 1 FROM harness_run_engines r WHERE r.session_id=m.session_id AND r.generation<>1)
        AND NOT EXISTS (SELECT 1 FROM harness_approvals a WHERE a.session_id=m.session_id AND a.decision='pending')
        AND EXISTS (SELECT 1 FROM harness_session_engines old WHERE old.session_id=m.session_id AND old.generation=1 AND old.engine='eino' AND old.active=0)
        AND m.source_head=COALESCE((SELECT event_id FROM eino_session_events h WHERE h.session_id=m.session_id ORDER BY seq DESC LIMIT 1),'')
        AND m.native_count=(SELECT COUNT(*) FROM events e WHERE e.app_name=b.app_name AND e.user_id=b.user_id AND e.session_id=b.native_session_id)
        AND m.native_head=COALESCE((SELECT id FROM events e WHERE e.app_name=b.app_name AND e.user_id=b.user_id AND e.session_id=b.native_session_id ORDER BY timestamp DESC,id DESC LIMIT 1),'')`).Scan(&r.RollbackCandidates)
}

// Private role sessions are never independent session owners. Require the
// exact call identity and run generation plus an active lease or a retained
// continuation. Never exclude sessions solely by their prefix.
func inspectPrivateRoleOwners(ctx context.Context, tx *sql.Tx, tables map[string]bool, r *EngineMigrationReport) error {
	const orphan = `FROM sessions s WHERE s.app_name='deerflow' AND NOT EXISTS
	(SELECT 1 FROM harness_session_engines b WHERE b.engine='adk' AND s.app_name=b.app_name AND s.user_id=b.user_id AND s.id=b.native_session_id)`
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) `+orphan).Scan(&count); err != nil {
		return err
	}
	r.InvalidBindings += count
	if count == 0 || !tables["harness_foreground_delegations"] || !tables["harness_agent_invocations"] {
		return nil
	}
	ownership := "0"
	if tables["harness_executions"] {
		ownership += ` OR (b.active=1 AND EXISTS(SELECT 1 FROM harness_executions e WHERE e.run_id=d.run_id AND e.root_budget_id=i.root_id
			AND e.session_id=b.session_id AND e.status IN ('running','resuming','suspending','waiting_input')))`
	}
	if tables["harness_background_specs"] && tables["budget_members"] && tables["eino_background_tasks"] {
		ownership += ` OR (b.active=1 AND EXISTS(SELECT 1 FROM harness_background_specs t
			JOIN budget_members m ON m.id=t.task_id AND m.session_id=t.child_session_id AND m.root_id=i.root_id
			JOIN eino_background_tasks k ON k.id=t.task_id
			WHERE t.task_id=d.run_id AND t.child_session_id=b.session_id AND k.status IN ('running','pending','suspended','waiting_input')))`
	}
	prefix := ""
	if tables["harness_role_contexts"] && tables["harness_role_context_stages"] {
		prefix = retainedRoleSessions + " "
		ownership += ` OR EXISTS(SELECT 1 FROM retained p WHERE p.run_id=d.run_id AND p.role_id=i.id AND p.root_id=i.root_id)`
	}
	rows, err := tx.QueryContext(ctx, prefix+`SELECT d.invocation_id,d.run_id,i.parent_id,d.tool_call_id
FROM harness_foreground_delegations d
JOIN harness_agent_invocations i ON i.id=d.invocation_id
JOIN harness_runs h ON h.id=d.run_id
JOIN harness_run_engines r ON r.run_id=d.run_id AND r.session_id=h.session_id
JOIN harness_session_engines b ON b.session_id=r.session_id AND b.generation=r.generation
JOIN (SELECT s.app_name,s.user_id,s.id `+orphan+`) n ON n.app_name=b.app_name AND n.user_id=b.user_id
AND n.id='df-role:'||b.native_session_id||':'||substr(d.invocation_id,6)
WHERE b.engine='adk' AND (`+ownership+`)`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, run, parent, call string
		if err = rows.Scan(&id, &run, &parent, &call); err != nil {
			return err
		}
		if call != "" && id == agents.ForegroundRoleID(run, parent, call) {
			r.InvalidBindings--
		}
	}
	return rows.Err()
}
