package statusfeed

import (
	"fmt"
	"strings"
)

// Use the same root owners as the task-tree query. Nested workers can have
// private session IDs. Lease renewals and write-lock probes change no display
// data and must not keep an idle panel reading the tree.
func triggers(feedID int64) string {
	const root = "(SELECT session_id FROM budget_roots WHERE id=ROW.root_id)"
	const task = "(SELECT root_session_id FROM harness_background_tree WHERE task_id=ROW.task_id)"
	var sql strings.Builder
	// Names, predicates and expressions below are fixed schema, never client input.
	for _, source := range []struct {
		table, session, scope, changed string
	}{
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
	} {
		for _, op := range []string{"INSERT", "UPDATE", "DELETE"} {
			row, condition := "NEW", ""
			if op == "DELETE" {
				row = "OLD"
			} else if op == "UPDATE" {
				if source.changed == "" {
					continue
				}
				condition = " WHEN " + source.changed
			}
			session := strings.ReplaceAll(source.session, "ROW.", row+".")
			fmt.Fprintf(&sql, `CREATE TEMP TRIGGER IF NOT EXISTS panel_%s_%s AFTER %s ON main.%s%s BEGIN
 INSERT INTO harness_status_versions(session_id,%s) SELECT id,1 FROM harness_sessions WHERE id=%s
 ON CONFLICT(session_id) DO UPDATE SET %s=%s+1; END;
`, source.table, op, op, source.table, condition, source.scope, session, source.scope, source.scope)
		}
	}
	for _, op := range []string{"INSERT", "UPDATE"} {
		fmt.Fprintf(&sql, "CREATE TEMP TRIGGER IF NOT EXISTS panel_wake_%s AFTER %s ON main.harness_status_versions BEGIN SELECT deerflow_status_wake(%d,NEW.session_id); END;\n", op, op, feedID)
	}
	return sql.String()
}
