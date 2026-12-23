package runtime

import (
	"context"
	"database/sql"
	"regexp"
	"strings"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

// Audit rows never authorize dispatch. A cleared row is not recreated by a
// receipt update, a checkpoint resume or loading a previous review.
const auditSchema = `
CREATE TABLE IF NOT EXISTS harness_permission_program_pins (
 review_id TEXT PRIMARY KEY REFERENCES harness_permission_reviews(id) ON DELETE CASCADE,
 digest TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS harness_permission_audit_logs (
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 run_id TEXT NOT NULL REFERENCES harness_runs(id) ON DELETE CASCADE,
 call_id TEXT NOT NULL, at_ms INTEGER NOT NULL,
 source TEXT NOT NULL, channel TEXT NOT NULL DEFAULT '', mode TEXT NOT NULL,
 tool TEXT NOT NULL, route TEXT NOT NULL, rule_id TEXT NOT NULL DEFAULT '',
 decision TEXT NOT NULL DEFAULT 'PENDING', grant_kind TEXT NOT NULL DEFAULT '',
 grant_state TEXT NOT NULL DEFAULT '', outcome TEXT NOT NULL DEFAULT 'pending',
 failure TEXT NOT NULL DEFAULT '', review TEXT, scripts INTEGER NOT NULL DEFAULT 0,
 verified INTEGER NOT NULL DEFAULT 0, indirect INTEGER NOT NULL DEFAULT 0,
 UNIQUE(run_id,call_id));
CREATE INDEX IF NOT EXISTS permission_audit_expiry ON harness_permission_audit_logs(at_ms,seq);
CREATE TABLE IF NOT EXISTS harness_permission_audit_meta (
 id INTEGER PRIMARY KEY CHECK(id=1), last_cleanup INTEGER NOT NULL DEFAULT 0);
`

// Import existing reviewer summaries once. Never rebuild cleared history from
// receipts or infer whether a historical human approved a checkpoint.
func migratePermissionAudit(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, auditSchema); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO harness_permission_audit_meta(id) VALUES(1)")
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n > 0 {
		// A receipt and an AI summary for the same call represent one event.
		// Use the receipt timestamp for ordering and only the latest grant.
		_, err = tx.ExecContext(ctx, `WITH reviews AS (
 SELECT r.run_id,CASE WHEN json_extract(CAST(r.summary AS TEXT),'$.tool')='external_acp' THEN 'external/'||r.id ELSE r.call_id END call_id,
   CAST(r.summary AS TEXT) body,r.intent_id,(SELECT count(*) FROM json_each(r.scripts)) scripts,
   json_extract(CAST(r.summary AS TEXT),'$.source') source,
   json_extract(CAST(x.config AS TEXT),'$.automationScope') scope
 FROM harness_permission_reviews r LEFT JOIN harness_executions x ON x.run_id=r.run_id
), prior AS (
 SELECT run_id,source, CASE WHEN scope LIKE 'channel:%:%' THEN substr(substr(scope,9),1,instr(substr(scope,9),':')-1) ELSE '' END channel
 FROM reviews GROUP BY run_id
), calls AS (
 SELECT run_id,call_id FROM reviews UNION
 SELECT p.run_id,t.tool_call_id FROM prior p JOIN harness_tool_receipts t USING(run_id)
), old AS (
 SELECT c.run_id,c.call_id,p.source,p.channel,t.state,r.body,r.scripts,
   coalesce(json_extract(CAST(t.receipt AS TEXT),'$.createdAt'),json_extract(r.body,'$.at')) stamp,
   coalesce(json_extract(r.body,'$.tool'),json_extract(CAST(t.receipt AS TEXT),'$.toolName')) tool,
   json_extract(CAST(t.receipt AS TEXT),'$.error') error,
   g.decision grant_kind,g.state grant_state
 FROM calls c JOIN prior p ON p.run_id=c.run_id
 LEFT JOIN reviews r ON r.run_id=c.run_id AND r.call_id=c.call_id
 LEFT JOIN harness_tool_receipts t ON t.run_id=c.run_id AND t.tool_call_id=c.call_id
 LEFT JOIN harness_execution_intents i ON i.run_id=c.run_id AND i.tool_call_id=c.call_id
 LEFT JOIN harness_execution_grants g ON g.rowid=(SELECT max(rowid) FROM harness_execution_grants
    WHERE run_id=c.run_id AND intent_id=coalesce(r.intent_id,i.id))
)
INSERT OR IGNORE INTO harness_permission_audit_logs(run_id,call_id,at_ms,source,channel,mode,tool,route,decision,grant_kind,grant_state,outcome,failure,review,scripts)
 SELECT run_id,call_id,CAST(unixepoch(stamp,'subsec')*1000 AS INTEGER),source,
  CASE WHEN length(channel)<=128 AND channel NOT GLOB '*[^A-Za-z0-9_.-]*' THEN channel ELSE '' END,'auto',
  CASE WHEN length(tool) BETWEEN 1 AND 128 AND tool NOT GLOB '*[^A-Za-z0-9_.:/-]*' THEN tool ELSE 'external' END,
  CASE WHEN body IS NULL THEN 'historical' ELSE 'ai_review' END,
  CASE WHEN grant_kind LIKE 'reject%' THEN 'DENY' WHEN grant_kind LIKE 'allow%' THEN 'ALLOW'
   WHEN body IS NOT NULL THEN json_extract(body,'$.decision')
   WHEN state IN ('completed','started','no_effect') THEN 'ALLOW' ELSE 'UNKNOWN' END,
  coalesce(grant_kind,''),coalesce(grant_state,''),coalesce(state,'unknown'),
  CASE WHEN tool='write_file' AND instr(error,'file_version_conflict')>0 THEN 'file_version_conflict'
   WHEN tool='read_file' AND instr(error,'requires expected_version')>0 THEN 'expected_version' ELSE '' END,
  body,coalesce(scripts,0) FROM old ORDER BY unixepoch(stamp,'subsec'),call_id`)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

var auditIdentifier = regexp.MustCompile("^[A-Za-z0-9._:/-]{1,128}$")

func auditName(name string) string {
	if !auditIdentifier.MatchString(name) {
		return ""
	}
	return name
}

func auditScope(x harness.Session, background bool) (string, string, string) {
	source, channel, mode := reviewSource(x), "", x.ApprovalMode
	if kind, rest, ok := strings.Cut(x.AutomationScope, ":"); ok && kind == "channel" {
		id, _, _ := strings.Cut(rest, ":")
		channel = auditName(id)
	}
	if x.Team != nil && x.Team.PermissionCeiling != "" {
		mode = x.Team.PermissionCeiling
	}
	if mode == "" {
		mode = harness.ApprovalAuto
	}
	if x.IsReadOnly() || x.Mode == "plan" {
		mode = harness.ApprovalReadOnly
	}
	if background {
		source = "background"
	}
	return source, channel, mode
}

func startPermissionAudit(ctx context.Context, tx *sql.Tx, e harness.RunEvent, background bool, now time.Time) error {
	var a harness.PermissionTrace
	if e.PermissionTrace != nil {
		a = *e.PermissionTrace
	}
	if attempt, ok := ctx.Value(executionAttemptKey{}).(*executionAttempt); ok {
		a.Session = attempt.req.Session
	}
	source, channel, mode := auditScope(a.Session, background)
	route, decision := a.Route, "PENDING"
	if route == "" {
		route = "pending"
	}
	switch route {
	case "policy_deny", "scope_restriction":
		decision = "DENY"
	case "builtin_safe", "full_access", "policy_allow":
		decision = "ALLOW"
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO harness_permission_audit_logs(run_id,call_id,at_ms,source,channel,mode,tool,route,rule_id,decision)
 VALUES(?,?,?,?,?,?,?,?,?,?)`, e.RunID, e.ToolCallID, now.UnixMilli(), source, channel, mode, auditName(e.ToolName), route, auditName(a.RuleID), decision)
	return err
}

func auditDelegationEvent(kind string) bool {
	switch kind {
	case "subagent_start", "subagent_resumed", "subagent_suspended", "subagent_end", "background_wait_start", "background_wait_suspended", "background_wait_end":
		return true
	}
	return false
}

// A native delegation without effects intentionally has no execution receipt.
// Preserve its admission in the audit without introducing a resumable grant.
func auditDelegationTx(ctx context.Context, tx *sql.Tx, e harness.RunEvent) error {
	if e.PermissionTrace != nil {
		_, bg := ctx.Value(backgroundInteractionAttemptKey{}).(*BackgroundInteractionAttempt)
		if err := startPermissionAudit(ctx, tx, e, bg, time.Now()); err != nil {
			return err
		}
	}
	state := e.Status
	if state == "in_progress" {
		state = "started"
	}
	_, err := tx.ExecContext(ctx, "UPDATE harness_permission_audit_logs SET outcome=? WHERE run_id=? AND call_id=?", state, e.RunID, e.ToolCallID)
	return err
}

type auditChoice struct{ route, rule string }
type auditChoiceKey struct{}

func (a *auditChoice) ctx(ctx context.Context) context.Context {
	return context.WithValue(ctx, auditChoiceKey{}, a)
}
func pickAudit(ctx context.Context, route string) {
	if a, _ := ctx.Value(auditChoiceKey{}).(*auditChoice); a != nil {
		a.route = route
	}
}

func auditPolicyRoute(x harness.Session, d harness.PermissionDecision) string {
	if x.TeamControlled() {
		return "team_coordinator"
	}
	if d == "" {
		return "human_review"
	}
	if auditDecision(d) == "DENY" {
		return "policy_deny"
	}
	if x.ApprovalMode == harness.ApprovalFullAccess {
		return "full_access"
	}
	return "policy_allow"
}

func auditDecision(d harness.PermissionDecision) string {
	switch d {
	case harness.AllowAlways, harness.AllowOnce, harness.AllowSecretRefresh, harness.AllowWorkspace, harness.AllowWorkspaceSecretRefresh:
		return "ALLOW"
	case harness.RejectAlways, harness.RejectOnce:
		return "DENY"
	default:
		return "CANCELLED"
	}
}
func auditGrantTx(ctx context.Context, tx *sql.Tx, p harness.PermissionRequest, d harness.PermissionDecision, a auditChoice, state string) error {
	if a.route == "" {
		a.route = "human_review"
	}
	_, err := tx.ExecContext(ctx, `UPDATE harness_permission_audit_logs SET route=?,decision=?,grant_kind=?,grant_state=?,
 rule_id=CASE WHEN ?='' THEN rule_id ELSE ? END WHERE run_id=? AND call_id=?`,
		a.route, auditDecision(d), d, state, auditName(a.rule), auditName(a.rule), p.RunID, p.ToolCallID)
	return err
}

func auditReviewTx(ctx context.Context, tx *sql.Tx, p harness.PermissionRequest, x harness.Session, summary ReviewSummary, body []byte, scripts int, indirect bool) error {
	source, channel, mode := auditScope(x, summary.Source == "background")
	call := p.ToolCallID
	if p.ExternalACPParentID != "" {
		call = "external/" + p.ID
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO harness_permission_audit_logs
 (run_id,call_id,at_ms,source,channel,mode,tool,route,decision,review,scripts,indirect)
 VALUES(?,?,?,?,?,?,?,'ai_review',?,?,?,?)
 ON CONFLICT(run_id,call_id) DO UPDATE SET route='ai_review',review=excluded.review,scripts=excluded.scripts,
 indirect=excluded.indirect,decision=excluded.decision`, p.RunID, call, time.Now().UnixMilli(), source, channel, mode, auditName(summary.Tool), summary.Decision, string(body), scripts, indirect)
	return err
}

// Capture the broker's final answer independently of a prior AI recommendation.
// Remote ACP calls have no local execution receipt or resumable grant.
func (s *Store) auditLive(ctx context.Context, x harness.Session, p harness.PermissionRequest, d harness.PermissionDecision, a auditChoice, bg bool) error {
	return withExecutionTransaction(ctx, s, func(tx *sql.Tx) error {
		state := "issued"
		if p.ExternalACPParentID != "" {
			source, ch, mode := auditScope(x, bg)
			p.ToolCallID = "external/" + p.ID
			state = "returned"
			_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO harness_permission_audit_logs
      (run_id,call_id,at_ms,source,channel,mode,tool,route,outcome) VALUES(?,?,?,?,?,?,'external_acp','pending','external')`,
				p.RunID, p.ToolCallID, time.Now().UnixMilli(), source, ch, mode)
			if err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, "UPDATE harness_permission_audit_logs SET outcome='external' WHERE run_id=? AND call_id=?", p.RunID, p.ToolCallID); err != nil {
				return err
			}
		}
		return auditGrantTx(ctx, tx, p, d, a, state)
	})
}

func auditReceiptTx(ctx context.Context, tx *sql.Tx, r harness.ToolReceipt) error {
	if r.State == harness.ReceiptStarted && r.Version > 2 {
		return nil
	}
	failure := r.FailureCode
	if r.State != harness.ReceiptCompleted && r.State != harness.ReceiptStarted {
		switch {
		case r.ToolName == "write_file" && strings.Contains(r.Error, "file_version_conflict"):
			failure = "file_version_conflict"
		case r.ToolName == "read_file" && strings.Contains(r.Error, "requires expected_version"):
			failure = "expected_version"
		}
	}
	_, err := tx.ExecContext(ctx, `UPDATE harness_permission_audit_logs SET outcome=?,failure=?,
 verified=CASE WHEN (scripts>0 OR indirect=1) AND ?='started' AND json_extract(review,'$.decision')='ALLOW' THEN 1 ELSE verified END,
 grant_state=CASE WHEN grant_state NOT IN ('ready','issued') THEN grant_state
    WHEN ?='started' OR decision='DENY' THEN 'consumed' ELSE 'revoked' END,
 decision=CASE WHEN decision<>'PENDING' THEN decision WHEN ?='started' THEN 'ALLOW'
    WHEN ?='permission' THEN 'DENY' ELSE 'CANCELLED' END
 WHERE run_id=? AND call_id=?`, r.State, failure, r.State, r.State, r.State, failure, r.RunID, r.ToolCallID)
	return err
}
