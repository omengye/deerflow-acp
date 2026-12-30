package statusfeed

import (
	"fmt"
	"strings"
)

type source struct {
	table, session, scope, changed string
}

// Use the same root owners as the task-tree query. Nested workers can have
// private session IDs. Lease renewals and write-lock probes change no display
// data and must not keep an idle panel reading the tree.
func triggers(feedID int64) string {
	const root = "(SELECT session_id FROM budget_roots WHERE id=ROW.root_id)"
	const task = "(SELECT root_session_id FROM harness_background_tree WHERE task_id=ROW.task_id)"
	var sql strings.Builder
	// Names, predicates and expressions below are fixed schema, never client input.
	writeTriggers(&sql, []source{
		{"budget_roots", "ROW.session_id", "tree", "OLD.model_calls!=NEW.model_calls OR OLD.tool_calls!=NEW.tool_calls OR OLD.spent_tokens!=NEW.spent_tokens OR OLD.held_tokens!=NEW.held_tokens OR OLD.blocked_reason!=NEW.blocked_reason"},
		{"budget_reservations", root, "tree", "OLD.state!=NEW.state OR OLD.usage_json IS NOT NEW.usage_json"},
		{"harness_agent_invocations", root, "tree", ""},
		{"harness_agent_states", root, "tree", "OLD.version!=NEW.version"},
		{"harness_task_tree_stops", root, "tree", ""},
		{"harness_background_tree", "ROW.root_session_id", "tree", ""},
		{"eino_background_tasks", "(SELECT root_session_id FROM harness_background_tree WHERE task_id=ROW.id)", "tree", "OLD.status!=NEW.status"},
		{"harness_background_stops", task, "tree", ""},
		{"harness_background_bindings", task, "tree", "OLD.blocked_reason!=NEW.blocked_reason"},
		{"harness_background_resources", task, "tree", "OLD.version!=NEW.version OR OLD.state!=NEW.state"},
		{"harness_background_permission_intents", task, "tree", "OLD.version!=NEW.version OR OLD.state!=NEW.state"},
		{"harness_background_permission_manifests", task, "tree", "OLD.state!=NEW.state"},
		{"harness_artifact_owners", "ROW.root_session_id", "tree", ""},
		{"harness_runs", "ROW.session_id", "tree", "OLD.status!=NEW.status"},
		{"harness_executions", "ROW.session_id", "execution", "OLD.version!=NEW.version"},
		{"harness_session_budget_changes", "ROW.session_id", "budget", ""},

		// Match the projections in personal_today.go. Ledger settlements,
		// unblocked foreground runs and automatic reviews are not Bot work.
		{"harness_executions", "ROW.session_id", "overview", "OLD.version!=NEW.version OR OLD.status!=NEW.status OR OLD.blocked_reason!=NEW.blocked_reason"},
		{"harness_execution_intents", "(SELECT session_id FROM harness_executions WHERE run_id=ROW.run_id AND status='waiting_input')", "overview", "OLD.state!=NEW.state OR OLD.version!=NEW.version"},
		{"harness_conversation_turns", "ROW.session_id", "overview", "OLD.active!=NEW.active"},
		{"harness_background_tree", "ROW.root_session_id", "overview", ""},
		{"eino_background_tasks", "(SELECT root_session_id FROM harness_background_tree WHERE task_id=ROW.id)", "overview", "OLD.status!=NEW.status"},
		{"harness_background_bindings", task, "overview", "OLD.blocked_reason!=NEW.blocked_reason"},
		{"harness_background_continuation_links", task, "overview", ""},
		{"harness_background_permission_intents", task, "overview", "OLD.version!=NEW.version OR OLD.state!=NEW.state"},
		{"harness_background_wait_manifests", task, "overview", "OLD.state!=NEW.state"},
		{"harness_background_role_cancellations", task, "overview", ""},
	})
	for _, op := range []string{"INSERT", "UPDATE"} {
		fmt.Fprintf(&sql, "CREATE TEMP TRIGGER IF NOT EXISTS panel_wake_%s AFTER %s ON main.harness_status_versions BEGIN SELECT deerflow_status_wake(%d,NEW.session_id); END;\n", op, op, feedID)
	}
	return sql.String()
}

func scheduleTriggers() string {
	// A scheduled run can use another execution session. Only its desktop
	// source owns the occurrence in the overview.
	owner := func(column string) string {
		return fmt.Sprintf(`CASE WHEN json_valid(CAST(%[1]s AS TEXT)) THEN
 CASE WHEN json_extract(CAST(%[1]s AS TEXT),'$.notify.channel')='desktop' AND json_extract(CAST(%[1]s AS TEXT),'$.notify.conversation')='bot_current'
 THEN (SELECT json_extract(value,'$.main_session_id') FROM harness_node_meta WHERE key='personal.home.v1' AND json_valid(value))
 WHEN json_extract(CAST(%[1]s AS TEXT),'$.notify.channel')='desktop' AND COALESCE(json_extract(CAST(%[1]s AS TEXT),'$.notify.conversation'),'') NOT IN ('','desktop','bot_current')
 THEN json_extract(CAST(%[1]s AS TEXT),'$.notify.conversation')
 WHEN json_extract(CAST(%[1]s AS TEXT),'$.source.kind')='desktop'
 THEN json_extract(CAST(%[1]s AS TEXT),'$.source.session_id') END END`, column)
	}
	var sql strings.Builder
	writeTriggers(&sql, []source{
		{"harness_schedule_occurrences", "(SELECT " + owner("spec") + " FROM harness_schedules WHERE id=ROW.schedule_id)", "overview", "OLD.status!=NEW.status OR OLD.notify_state!=NEW.notify_state OR OLD.text!=NEW.text OR OLD.history_deleted!=NEW.history_deleted"},
		{"harness_schedules", owner("ROW.spec"), "overview", "OLD.paused!=NEW.paused OR OLD.pause_reason!=NEW.pause_reason OR OLD.spec IS NOT NEW.spec"},
	})
	return sql.String()
}

// Use the same transaction as the source mutation. A history topic can have
// no attached client. Wake its current Bot too, without forwarding its ID or
// invalidating the main session's tree. Invalid home metadata has no owner.
const overviewOwners = `WITH changed(id) AS (SELECT %s),
 home(doc) AS (SELECT CASE WHEN json_valid(value) THEN value END FROM harness_node_meta WHERE key='personal.home.v1')
 SELECT id FROM changed UNION ALL
 SELECT json_extract(doc,'$.main_session_id') FROM home
 WHERE EXISTS(SELECT 1 FROM json_each(doc,'$.past_sessions') AS past, changed
 WHERE CASE WHEN past.type='object' THEN json_extract(past.value,'$.session_id') END=changed.id)`

const inOverview = `(ROW.status IN ('waiting_input','suspended','needs_reconciliation','unknown')
 OR (ROW.status IN ('running','resuming','suspending') AND ROW.blocked_reason<>''))`

func writeTriggers(sql *strings.Builder, sources []source) {
	for _, source := range sources {
		for _, op := range []string{"INSERT", "UPDATE", "DELETE"} {
			if source.table == "harness_conversation_turns" && op != "UPDATE" {
				continue // only a rewind changes the existing projection
			}
			if source.table == "harness_schedules" && op == "INSERT" {
				continue // a plan without occurrences has no overview row
			}
			row, condition := "NEW", ""
			if op == "DELETE" {
				row = "OLD"
			} else if op == "UPDATE" {
				if source.changed == "" {
					continue
				}
				condition = " WHEN (" + source.changed + ")"
			}
			session := strings.ReplaceAll(source.session, "ROW.", row+".")
			owners := "=" + session
			if source.scope == "overview" {
				if source.table == "harness_executions" {
					// An item leaving the overview also needs to disappear.
					if op == "UPDATE" {
						condition += " AND (" + strings.ReplaceAll(inOverview, "ROW.", "OLD.") + " OR " + strings.ReplaceAll(inOverview, "ROW.", "NEW.") + ")"
					} else {
						condition = " WHEN " + strings.ReplaceAll(inOverview, "ROW.", row+".")
					}
				}
				owners = " IN (" + fmt.Sprintf(overviewOwners, session) + ")"
			}
			fmt.Fprintf(sql, `CREATE TEMP TRIGGER IF NOT EXISTS panel_%s_%s_%s AFTER %s ON main.%s%s BEGIN
 INSERT INTO harness_status_versions(session_id,%s) SELECT id,1 FROM harness_sessions WHERE id%s
 ON CONFLICT(session_id) DO UPDATE SET %s=%s+1; END;
`, source.table, source.scope, op, op, source.table, condition, source.scope, owners, source.scope, source.scope)
		}
	}
}
