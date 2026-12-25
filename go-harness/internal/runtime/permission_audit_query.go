package runtime

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

// Resolve user-visible session metadata on demand. A background child is
// private to the scheduler and may only be opened through its foreground root.
func (s *Store) PermissionAuditSession(ctx context.Context, run string) (harness.Session, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT CASE WHEN a.source='background' THEN coalesce(b.session_id,r.session_id) ELSE r.session_id END
 FROM harness_permission_audit_logs a JOIN harness_runs r ON r.id=a.run_id
 LEFT JOIN budget_members m ON m.id=r.id LEFT JOIN budget_roots b ON b.id=m.root_id WHERE a.run_id=? LIMIT 1`, run).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return harness.Session{}, harness.ErrNotFound
	}
	if err != nil {
		return harness.Session{}, err
	}
	return s.ManagementSession(ctx, id)
}

type AuditFilter struct {
	IncludeCommands bool   `json:"include_commands"`
	Days            int    `json:"days"`
	AIOnly          bool   `json:"ai_only"`
	Source          string `json:"source"`
	Decision        string `json:"decision"`
	Before          int64  `json:"before"`
}

type AuditEntry struct {
	Command    *CommandView   `json:"command,omitempty"`
	Seq        int64          `json:"seq"`
	At         int64          `json:"at_ms"`
	Tool       string         `json:"tool"`
	Mode       string         `json:"mode"`
	Route      string         `json:"route"`
	Rule       string         `json:"rule,omitempty"`
	Decision   string         `json:"decision"`
	Grant      string         `json:"grant,omitempty"`
	GrantState string         `json:"grant_state,omitempty"`
	Outcome    string         `json:"outcome"`
	Failure    string         `json:"failure,omitempty"`
	Review     *ReviewSummary `json:"review,omitempty"`
	Scripts    int            `json:"scripts"`
	Verified   bool           `json:"verified"`
	Indirect   bool           `json:"indirect"`
}

type AuditTotals struct {
	Calls   int   `json:"calls"`
	Allowed int   `json:"allowed"`
	Denied  int   `json:"denied"`
	Asked   int   `json:"asked"`
	Human   int   `json:"human"`
	Batches int   `json:"batches"`
	Elapsed int64 `json:"elapsed_ms"`
	Tokens  int64 `json:"tokens"`
}
type AuditTask struct {
	Run     string       `json:"run_id"`
	Session string       `json:"session_id"`
	Source  string       `json:"source"`
	Channel string       `json:"channel,omitempty"`
	Started string       `json:"started"`
	Totals  AuditTotals  `json:"totals"`
	Entries []AuditEntry `json:"entries"`
}
type AuditPage struct {
	Tasks         []*AuditTask `json:"tasks"`
	Stats         AuditTotals  `json:"last_day"`
	Sources       []string     `json:"channels"`
	Next          int64        `json:"next"`
	Count         int          `json:"count"`
	LastCleanup   int64        `json:"last_cleanup"`
	RetentionDays int          `json:"retention_days"`
	MaxRecords    int          `json:"max_records"`
}

// A batch has one latency and one usage settlement even if its operations
// reach different decisions. Window totals always cover the whole task.
func auditTotals(ctx context.Context, tx *sql.Tx, clause string, arg any) (AuditTotals, error) {
	var t AuditTotals
	err := tx.QueryRowContext(ctx, `WITH a AS (
 SELECT route,CASE WHEN json_extract(review,'$.batch')<>'' THEN json_extract(review,'$.decision') END d,json_extract(review,'$.batch') batch,
 json_extract(review,'$.elapsed_ms') ms,json_extract(review,'$.usage.totalTokens') tokens
 FROM harness_permission_audit_logs WHERE `+clause+`),
 b AS (SELECT batch,max(ms) ms FROM a WHERE batch<>'' GROUP BY batch)
 SELECT count(*),count(*) FILTER(WHERE d='ALLOW'),count(*) FILTER(WHERE d='DENY'),count(*) FILTER(WHERE d='ASK'),
 count(*) FILTER(WHERE route='human_review'),(SELECT count(*) FROM b),
 coalesce((SELECT sum(ms) FROM b),0),coalesce(sum(tokens),0) FROM a`, arg).
		Scan(&t.Calls, &t.Allowed, &t.Denied, &t.Asked, &t.Human, &t.Batches, &t.Elapsed, &t.Tokens)
	return t, err
}

func (s *Store) PermissionAuditPage(ctx context.Context, f AuditFilter, policy harness.PermissionAuditPolicy) (AuditPage, error) {
	page := AuditPage{Tasks: []*AuditTask{}, Sources: []string{}, RetentionDays: policy.Days, MaxRecords: policy.MaxRecords}
	if f.Days == 0 {
		f.Days = policy.Days
	}
	if f.Before < 0 || f.Days < 1 || f.Days > 30 || f.Source != "" && auditName(f.Source) == "" {
		return page, harness.ErrInvalidInput
	}
	switch f.Decision {
	case "", "ALLOW", "DENY", "ASK", "PENDING", "CANCELLED":
	default:
		return page, harness.ErrInvalidInput
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return page, err
	}
	defer tx.Rollback()
	now := time.Now().UTC()
	if err = tx.QueryRowContext(ctx, "SELECT (SELECT count(*) FROM harness_permission_audit_logs),last_cleanup FROM harness_permission_audit_meta WHERE id=1").Scan(&page.Count, &page.LastCleanup); err != nil {
		return page, err
	}
	if page.Stats, err = auditTotals(ctx, tx, "at_ms>=?", now.Add(-24*time.Hour).UnixMilli()); err != nil {
		return page, err
	}
	channels, err := tx.QueryContext(ctx, "SELECT DISTINCT channel FROM harness_permission_audit_logs WHERE source='channel' AND channel<>'' ORDER BY channel")
	if err != nil {
		return page, err
	}
	defer channels.Close()
	for channels.Next() {
		var ch string
		if err = channels.Scan(&ch); err != nil {
			return page, err
		}
		page.Sources = append(page.Sources, ch)
	}
	if err = channels.Err(); err != nil {
		return page, err
	}
	const limit = 40
	var hasBgIntents bool
	_ = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='harness_background_permission_intents')`).Scan(&hasBgIntents)
	intentExpr := `(SELECT i.request FROM harness_execution_intents i WHERE i.run_id=a.run_id AND i.tool_call_id=a.call_id)`
	if hasBgIntents {
		intentExpr = `COALESCE(` + intentExpr + `,(SELECT b.request FROM harness_background_permission_intents b WHERE b.task_id=a.run_id AND b.tool_call_id=a.call_id))`
	}
	rows, err := tx.QueryContext(ctx, `SELECT a.seq,a.run_id,r.session_id,a.source,a.channel,r.created_at,
 a.at_ms,a.tool,a.mode,a.route,a.rule_id,a.decision,a.grant_kind,a.grant_state,a.outcome,a.failure,coalesce(a.review,''),a.scripts,a.verified,a.indirect,
 CASE WHEN ? AND a.tool IN ('execute','bash') THEN a.call_id END,
 CASE WHEN ? AND a.tool IN ('execute','bash') THEN `+intentExpr+` END
 FROM harness_permission_audit_logs a JOIN harness_runs r ON r.id=a.run_id
 WHERE a.at_ms>=? AND (?=0 OR a.seq<?) AND (NOT ? OR a.review IS NOT NULL)
 AND (?='' OR a.source=? OR (a.source='channel' AND 'channel:'||a.channel=?))
 AND (?='' OR CASE WHEN ? THEN json_extract(a.review,'$.decision') ELSE a.decision END=?)
 ORDER BY a.seq DESC LIMIT ?`, f.IncludeCommands, f.IncludeCommands, now.AddDate(0, 0, -min(policy.Days, f.Days)).UnixMilli(), f.Before, f.Before, f.AIOnly,
		f.Source, f.Source, f.Source, f.Decision, f.AIOnly, f.Decision, limit+1)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	tasks := make(map[string]*AuditTask)
	var last int64
	for i := 0; rows.Next(); i++ {
		if i == limit {
			page.Next = last
			break
		}
		var task AuditTask
		var a AuditEntry
		var raw string
		var call sql.NullString
		var request []byte
		if err = rows.Scan(&a.Seq, &task.Run, &task.Session, &task.Source, &task.Channel, &task.Started, &a.At, &a.Tool, &a.Mode, &a.Route, &a.Rule, &a.Decision, &a.Grant, &a.GrantState, &a.Outcome, &a.Failure, &raw, &a.Scripts, &a.Verified, &a.Indirect, &call, &request); err != nil {
			return page, err
		}
		if call.Valid {
			a.Command = auditCommand(task.Run, call.String, a.Tool, request).summary()
		}
		if raw != "" {
			if err = json.Unmarshal([]byte(raw), &a.Review); err != nil {
				return page, err
			}
		}
		if tasks[task.Run] == nil {
			tasks[task.Run] = &task
			page.Tasks = append(page.Tasks, &task)
		}
		t := tasks[task.Run]
		t.Entries = append(t.Entries, a)
		last = a.Seq
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return page, err
	}
	for _, task := range page.Tasks {
		if task.Totals, err = auditTotals(ctx, tx, "run_id=?", task.Run); err != nil {
			return page, err
		}
	}
	return page, tx.Commit()
}
