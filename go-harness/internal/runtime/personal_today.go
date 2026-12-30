package runtime

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/automation"
	"github.com/omengye/deerflow-acp/go-harness/internal/session"
)

// Today's view is a bounded read of existing state, never an attachment,
// notification acknowledgment, or a second task store.
const todayLimit = 50
const todayCandidates = 200

type PersonalToday struct {
	// The desktop hides the current foreground approval only while its
	// dialog is visible. Other reminders keep their own dismissal identity.
	OtherReminderKey string      `json:"other_reminder_key,omitempty"`
	ReminderKey      string      `json:"reminder_key,omitempty"`
	Revision         int64       `json:"revision"`
	Timezone         string      `json:"timezone"`
	Day              string      `json:"day"`
	Days             int         `json:"days,omitempty"`
	GeneratedAt      time.Time   `json:"generated_at"`
	Items            []TodayItem `json:"items"`
	Partial          bool        `json:"partial"`
}

type TodayItem struct {
	Kind        string    `json:"kind"`
	Key         string    `json:"key"`
	Source      string    `json:"source_session_id"`
	Title       string    `json:"title,omitempty"`
	Summary     string    `json:"summary,omitempty"`
	FailureKind string    `json:"failure_kind,omitempty"`
	Retries     int       `json:"retries,omitempty"`
	Group       string    `json:"group"`
	Status      string    `json:"status"`
	At          time.Time `json:"at"`
	Root        string    `json:"root_id,omitempty"`
	Node        string    `json:"node_id,omitempty"`
	Run         string    `json:"run_id,omitempty"`
	Schedule    string    `json:"schedule_id,omitempty"`
	Occurrence  string    `json:"occurrence_id,omitempty"`
	Delivery    string    `json:"delivery,omitempty"`
	Version     int64     `json:"version,omitempty"`
}

type todayView struct {
	PersonalToday
	current        string
	attention      []string
	otherAttention []string
	start, end     time.Time
	ids            string
	workspaces     map[string]string
	extPerms       map[string]string
	hasTurns       bool
}

const todayMaxDays = 7

func todayWindow(zone string, now time.Time) (time.Time, time.Time, error) {
	return todayWindowDays(zone, 1, now)
}

func todayWindowDays(zone string, days int, now time.Time) (time.Time, time.Time, error) {
	if days == 0 {
		days = 1
	}
	if days < 1 || days > todayMaxDays {
		return time.Time{}, time.Time{}, harness.ErrInvalidInput
	}
	if zone == "" {
		zone = automation.DefaultTimezone()
	}
	if zone == "Local" || len(zone) > 96 || strings.ContainsAny(zone, "\\:\x00") {
		return time.Time{}, time.Time{}, harness.ErrInvalidInput
	}
	loc, err := time.LoadLocation(zone)
	if err != nil {
		return time.Time{}, time.Time{}, harness.ErrInvalidInput
	}
	y, m, d := now.In(loc).Date()
	start := time.Date(y, m, d-(days-1), 0, 0, 0, 0, loc)
	return start, time.Date(y, m, d+1, 0, 0, 0, 0, loc), nil
}

// Metadata only. Prefer a localized generic label to displaying a prompt,
// command, path, credential-shaped string, or a multi-line description.
func todayTitle(value string) string {
	s := strings.TrimSpace(value)
	if len(s) > 192 || len([]rune(s)) > 56 || strings.Contains(s, "..") ||
		strings.Contains(s, "://") || strings.ContainsAny(s, "\\/=\r\n\t") {
		return ""
	}
	if len(s) >= 2 && s[1] == ':' && ((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z')) {
		return ""
	}
	lower := strings.ToLower(s)
	for _, word := range []string{"password", "secret", "token", "apikey", "api key", "api_key", "bearer", "sk-", "密钥", "口令", "密码", "凭据"} {
		if strings.Contains(lower, word) {
			return ""
		}
	}
	run := 0
	for _, r := range s {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune(" -_()（）·，：、。？！《》「」“”.,:#?!'", r) {
			return ""
		}
		if r < 128 && r != ' ' {
			run++
		} else {
			run = 0
		}
		if run > 24 {
			return ""
		}
	}
	return s
}

func todayRank(item TodayItem) int {
	switch item.Group {
	case "attention":
		if item.Status == "approval" {
			return 0
		}
		return 1
	case "active":
		return 2
	case "result":
		if item.Status == "failed" {
			return 3
		}
		return 4
	default:
		return 5
	}
}

func precedes(a, b TodayItem) bool {
	if todayRank(a) != todayRank(b) {
		return todayRank(a) < todayRank(b)
	}
	if !a.At.Equal(b.At) {
		return a.At.After(b.At)
	}
	return a.Key < b.Key
}

func (s *Store) PersonalToday(ctx context.Context, expected int64, zone string, now time.Time) (PersonalToday, error) {
	return s.PersonalTodayRangeWithLive(ctx, expected, zone, 1, now, nil)
}

func (s *Store) PersonalTodayWithLive(ctx context.Context, expected int64, zone string, now time.Time, externalPermissions map[string]string) (PersonalToday, error) {
	return s.PersonalTodayRangeWithLive(ctx, expected, zone, 1, now, externalPermissions)
}

func (s *Store) PersonalTodayRangeWithLive(ctx context.Context, expected int64, zone string, days int, now time.Time, externalPermissions map[string]string) (PersonalToday, error) {
	if days == 0 {
		days = 1
	}
	start, end, err := todayWindowDays(zone, days, now)
	if err != nil {
		return PersonalToday{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return PersonalToday{}, err
	}
	defer tx.Rollback()
	home, err := readHomeTx(ctx, tx)
	if err != nil {
		return PersonalToday{}, err
	}
	if expected != home.Revision {
		return PersonalToday{}, ErrHomeChanged
	}
	v := todayView{PersonalToday: PersonalToday{Revision: home.Revision, Timezone: start.Location().String(), Day: now.In(start.Location()).Format(time.DateOnly), GeneratedAt: now.UTC(), Items: []TodayItem{}}, start: start, end: end, extPerms: externalPermissions}
	if days > 1 {
		v.Days = days
	}
	if home.MainSessionID == "" {
		return v.PersonalToday, nil
	}
	if err = resolveHomeTx(ctx, tx, &home); err != nil {
		return PersonalToday{}, err
	}
	if home.State != "ready" {
		return PersonalToday{}, ErrHomeChanged
	}
	v.current = home.MainSessionID
	ids := []string{home.MainSessionID}
	v.workspaces = map[string]string{home.MainSessionID: home.Session.CWD}
	for _, ref := range home.PastSessions {
		ids = append(ids, ref.SessionID)
		v.workspaces[ref.SessionID] = ref.Session.CWD
	}
	raw, _ := json.Marshal(ids)
	v.ids = string(raw)
	tables, err := sessionTables(ctx, tx)
	if err != nil {
		return PersonalToday{}, err
	}
	v.hasTurns = tables["harness_conversation_turns"]
	if tables["harness_background_tree"] {
		if err = v.background(ctx, tx); err != nil {
			v.Partial = true
		}
	}
	if tables["harness_executions"] {
		if err = v.foreground(ctx, tx); err != nil {
			v.Partial = true
		}
	}
	if tables["harness_schedules"] {
		if err = v.schedules(ctx, tx); err != nil {
			v.Partial = true
		}
	}
	for _, item := range v.Items {
		if item.Group == "attention" && item.Kind == "schedule" {
			v.track(item, "")
		}
	}
	reminderKey := func(items []string) string {
		if len(items) == 0 {
			return ""
		}
		sort.Strings(items)
		raw, _ := json.Marshal([]any{s.nodeID, home.MainSessionID, home.Revision, items})
		return fmt.Sprintf("%.12x", sha256.Sum256(raw))
	}
	v.ReminderKey = reminderKey(v.attention)
	if len(v.otherAttention) != len(v.attention) {
		v.OtherReminderKey = reminderKey(v.otherAttention)
	}
	sort.Slice(v.Items, func(i, j int) bool { return precedes(v.Items[i], v.Items[j]) })
	if len(v.Items) > todayLimit {
		v.Partial = true
		v.Items = v.Items[:todayLimit]
	}
	return v.PersonalToday, nil
}

func (v *todayView) track(item TodayItem, pending string) {
	// A single run can still be waiting after only one of several decisions.
	// Identify the remaining intents without exposing them to the client.
	var version any = item.Version
	if item.Status == "approval" {
		version = pending
	}
	raw, _ := json.Marshal([]any{item.Key, item.Node, item.Run, item.Status, version})
	key := string(raw)
	v.attention = append(v.attention, key)
	if item.Kind != "foreground" || item.Status != "approval" || item.Source != v.current {
		v.otherAttention = append(v.otherAttention, key)
	}
}

func (v *todayView) foreground(ctx context.Context, tx *sql.Tx) error {
	rewoundFilter := ""
	if v.hasTurns {
		rewoundFilter = ` AND NOT (EXISTS(SELECT 1 FROM harness_conversation_turns ct WHERE ct.session_id=e.session_id AND ct.run_id=e.run_id AND ct.active=0)
            AND NOT EXISTS(SELECT 1 FROM harness_conversation_turns ct WHERE ct.session_id=e.session_id AND ct.run_id=e.run_id AND ct.active=1))`
	}
	rows, err := tx.QueryContext(ctx, `SELECT e.session_id,e.run_id,e.root_budget_id,e.status,e.version,e.updated_at,e.blocked_reason<>'',
        (SELECT json_group_array(json_array(i.id,i.version) ORDER BY i.id) FROM harness_execution_intents i WHERE i.run_id=e.run_id AND i.state='pending'),
        coalesce(json_array_length(CAST(e.manifest AS TEXT),'$.TaskWaits'),0)
        FROM harness_executions e WHERE e.session_id IN (SELECT value FROM json_each(?))
        AND (e.status IN ('waiting_input','suspended','needs_reconciliation','unknown') OR (e.status IN ('running','resuming','suspending') AND e.blocked_reason<>''))`+rewoundFilter+`
        ORDER BY e.updated_at DESC LIMIT ?`, v.ids, todayCandidates+1)
	if err != nil {
		return err
	}
	defer rows.Close()
	for i := 0; rows.Next(); i++ {
		if i == todayCandidates {
			v.Partial = true
			break
		}
		item := TodayItem{Kind: "foreground", Group: "attention"}
		var updated string
		var blocked bool
		var permission string
		var waits int
		if err = rows.Scan(&item.Source, &item.Run, &item.Root, &item.Status, &item.Version, &updated, &blocked, &permission, &waits); err != nil {
			return err
		}
		item.At, err = time.Parse(time.RFC3339Nano, updated)
		if err != nil {
			v.Partial = true
			continue
		}
		item.Key = "run/" + item.Source + "/" + item.Run
		item.Node = "root/" + item.Root
		switch {
		case blocked:
			item.Status = "blocked"
		// PreparePermission records a pending intent before Auto runs its
		// policy or model review. Only a committed wait needs a person.
		case item.Status == "waiting_input" && permission != "[]":
			item.Status = "approval"
		case item.Status == "waiting_input" && waits > 0:
			merged := false
			for _, bg := range v.Items {
				if bg.Source == item.Source && bg.Root == item.Root {
					merged = true
					break
				}
			}
			if merged {
				continue
			}
			item.Group, item.Status = "active", "task_wait"
		case item.Status == "waiting_input":
			item.Group, item.Status = "active", "refresh"
			v.Partial = true
		case item.Status != "suspended":
			item.Status = "unknown"
		}
		if item.Group == "attention" {
			v.track(item, permission)
		}
		v.Items = append(v.Items, item)
	}
	return rows.Err()
}

func (v *todayView) schedules(ctx context.Context, tx *sql.Tx) error {
	var hasAttentionReason, hasHistoryDeleted bool
	if err := tx.QueryRowContext(ctx, `SELECT
        EXISTS(SELECT 1 FROM pragma_table_info('harness_schedule_occurrences') WHERE name='attention_reason'),
        EXISTS(SELECT 1 FROM pragma_table_info('harness_schedule_occurrences') WHERE name='history_deleted')`).Scan(&hasAttentionReason, &hasHistoryDeleted); err != nil {
		return err
	}
	visible := "1"
	if hasHistoryDeleted {
		visible = "o.history_deleted=0"
	}
	reasonExpr := "''"
	if hasAttentionReason {
		reasonExpr = "COALESCE(o.attention_reason,'')"
	}
	// Match provenance before applying the bound. The occurrence's execution
	// session may be reused and is never evidence of who requested the job.
	// Schedules explicitly routed to Bot ("bot_current") are also visible here.
	rows, err := tx.QueryContext(ctx, `WITH plans AS (
        SELECT id,CAST(spec AS TEXT) AS doc,
          CASE WHEN paused=1 AND pause_reason='needs_attention' THEN
            (SELECT last.id FROM harness_schedule_occurrences last WHERE last.schedule_id=harness_schedules.id
             ORDER BY last.due_ms DESC,last.id DESC LIMIT 1) END AS paused_at
        FROM harness_schedules WHERE json_valid(CAST(spec AS TEXT))
    )
    SELECT o.id,o.schedule_id,o.due_ms,o.status,o.notify_state,
        COALESCE(json_extract(p.doc,'$.source.session_id'),''),
        COALESCE(json_extract(p.doc,'$.source.workspace'),''),
        COALESCE(json_extract(p.doc,'$.workspace'),''),
        COALESCE(substr(json_extract(p.doc,'$.name'),1,57),''),
        (o.status='failed' AND o.id IS p.paused_at),
        substr(o.text,1,2048),
        `+reasonExpr+`,
        COALESCE(json_extract(p.doc,'$.notify.channel')='desktop' AND json_extract(p.doc,'$.notify.conversation')='bot_current', 0)
        FROM plans p JOIN harness_schedule_occurrences o ON o.schedule_id=p.id
        WHERE `+visible+` AND (
            (json_extract(p.doc,'$.source.kind')='desktop' AND json_extract(p.doc,'$.source.session_id') IN (SELECT value FROM json_each(?)))
            OR (json_extract(p.doc,'$.notify.channel')='desktop' AND json_extract(p.doc,'$.notify.conversation')='bot_current')
        )
        AND (o.status IN ('running','unknown','needs_attention','waiting_input','suspended') OR (o.status='failed' AND o.id=p.paused_at) OR (o.due_ms>=? AND o.due_ms<?))
        ORDER BY CASE WHEN o.status IN ('unknown','needs_attention','waiting_input','suspended') OR (o.status='failed' AND o.id=p.paused_at) THEN 0 WHEN o.status='running' THEN 1
             WHEN o.status='skipped' OR o.notify_state='suppressed' THEN 3 ELSE 2 END,o.due_ms DESC,o.id DESC LIMIT ?`,
		v.ids, v.start.UnixMilli(), v.end.UnixMilli(), todayCandidates+1)
	if err != nil {
		return err
	}
	defer rows.Close()
	for i := 0; rows.Next(); i++ {
		if i == todayCandidates {
			v.Partial = true
			break
		}
		item := TodayItem{Kind: "schedule", Group: "result"}
		var ms int64
		var source automation.Source
		var cwd, title, body, attentionReason string
		var failedAndPaused, routedToBot bool
		if err = rows.Scan(&item.Occurrence, &item.Schedule, &ms, &item.Status, &item.Delivery, &source.SessionID, &source.Workspace, &cwd, &title, &failedAndPaused, &body, &attentionReason, &routedToBot); err != nil {
			return err
		}
		if _, inScope := v.workspaces[source.SessionID]; inScope {
			if !session.SameWorkspace(v.workspaces[source.SessionID], source.Workspace) || !session.SameWorkspace(source.Workspace, cwd) {
				if !routedToBot {
					continue
				}
				source.SessionID = v.current
			}
		} else if routedToBot {
			source.SessionID = v.current
		} else {
			continue
		}
		item.Source, item.Title, item.Key, item.At = source.SessionID, todayTitle(title), "schedule/"+item.Occurrence, time.UnixMilli(ms).UTC()
		switch item.Status {
		case "completed":
			item.Summary = todayGist(body)
		case "failed", "needs_attention", "unknown":
			item.FailureKind, item.Retries = classifyTodayFailure(body)
			if item.FailureKind == "" && attentionReason != "" {
				item.FailureKind, item.Retries = classifyTodayFailure(attentionReason)
			}
			item.Summary = todayGist(body)
			if item.Summary == "" && attentionReason != "" {
				item.Summary = todayGist(attentionReason)
			}
		}
		switch item.Delivery {
		case "", "suppressed", "enqueue_failed", "pending", "queued", "delivered", "failed", "sent", "unknown":
		default:
			item.Delivery = "unknown"
		}
		switch item.Status {
		case "running":
			item.Group = "active"
		case "unknown", "needs_attention", "waiting_input", "suspended":
			item.Group = "attention"
		case "skipped":
			item.Group = "quiet"
		case "completed":
			if item.Delivery == "suppressed" {
				item.Group = "quiet"
			}
		case "failed":
			if failedAndPaused {
				item.Group = "attention"
			}
		case "cancelled", "canceled":
		default:
			item.Status = "refresh"
			v.Partial = true
		}
		v.Items = append(v.Items, item)
	}
	return rows.Err()
}

func (v *todayView) background(ctx context.Context, tx *sql.Tx) error {
	extIDs := "[]"
	if len(v.extPerms) > 0 {
		keys := make([]string, 0, len(v.extPerms))
		for id := range v.extPerms {
			keys = append(keys, id)
		}
		if encoded, err := json.Marshal(keys); err == nil {
			extIDs = string(encoded)
		}
	}
	rewoundExpr := "0"
	if v.hasTurns {
		rewoundExpr = `(EXISTS(SELECT 1 FROM harness_conversation_turns ct WHERE ct.session_id=c.source AND ct.run_id=coalesce(json_extract(CAST(top.payload AS TEXT),'$.OriginRunID'),'') AND ct.active=0)
           AND NOT EXISTS(SELECT 1 FROM harness_conversation_turns ct WHERE ct.session_id=c.source AND ct.run_id=coalesce(json_extract(CAST(top.payload AS TEXT),'$.OriginRunID'),'') AND ct.active=1))`
	}
	// Tree depth is limited to three. Use the top-level logical invocation
	// for grouping and the physical task that needs attention for navigation.
	rows, err := tx.QueryContext(ctx, `WITH candidates AS (
       SELECT x.root_session_id AS source,x.task_id,x.depth,x.parent_task_id,
              t.status,t.version,b.blocked_reason<>'' AS blocked,r.updated_at
       FROM harness_background_tree x
       LEFT JOIN harness_background_bindings b ON b.task_id=x.task_id
       LEFT JOIN eino_background_tasks t ON t.id=x.task_id
       LEFT JOIN harness_runs r ON r.id=x.task_id
       WHERE x.root_session_id IN (SELECT value FROM json_each(?))
       AND NOT EXISTS (SELECT 1 FROM harness_background_continuation_links l WHERE l.previous_task_id=x.task_id)
       AND (t.status IS NULL OR t.status NOT IN ('completed','failed','canceled') OR r.updated_at IS NULL
           OR (r.updated_at>=? AND r.updated_at<?))
       ORDER BY CASE WHEN t.status='waiting_input' OR b.blocked_reason<>'' OR t.status='suspended' OR x.task_id IN (SELECT value FROM json_each(?)) THEN 0
                     WHEN t.status IN ('pending','running') THEN 1 WHEN t.status='failed' THEN 2 ELSE 3 END,
                r.updated_at DESC,x.task_id LIMIT ?
    )
    SELECT c.source,c.task_id,c.status,c.version,c.blocked,
       json_extract(CAST(b.payload AS TEXT),'$.RootBudgetID'),
       coalesce(nullif(json_extract(CAST(b.payload AS TEXT),'$.InvocationID'),''),'background/'||c.task_id),
       coalesce(nullif(json_extract(CAST(top.payload AS TEXT),'$.InvocationID'),''),'background/'||top.task_id),
       coalesce(substr(json_extract(CAST(first.payload AS TEXT),'$.Spec.Description'),1,57),''),
       json_extract(CAST(t.payload AS TEXT),'$.UpdatedAt'),
       coalesce(substr(json_extract(CAST(t.payload AS TEXT),'$.ResultError'),1,1024),''),
       (SELECT json_group_array(json_array(i.id,i.version) ORDER BY i.id) FROM harness_background_permission_intents i WHERE i.task_id=c.task_id AND i.state='pending'
           AND NOT EXISTS(SELECT 1 FROM harness_background_role_cancellations k WHERE k.task_id=i.task_id AND k.intent_id=i.id AND k.intent_version=i.version AND k.task_version=c.version)),
       EXISTS(SELECT 1 FROM harness_background_wait_manifests m WHERE m.task_id=c.task_id AND m.state='waiting'),
       EXISTS(SELECT 1 FROM harness_background_role_cancellations k WHERE k.task_id=c.task_id AND k.task_version=c.version),
       `+rewoundExpr+`
    FROM candidates c
    LEFT JOIN harness_background_tree parent ON parent.task_id=c.parent_task_id AND parent.root_session_id=c.source
    LEFT JOIN harness_background_bindings top ON top.task_id=CASE c.depth WHEN 1 THEN c.task_id WHEN 2 THEN parent.task_id ELSE parent.parent_task_id END
    LEFT JOIN eino_background_tasks first ON first.id=top.task_id
    LEFT JOIN harness_background_bindings b ON b.task_id=c.task_id
    LEFT JOIN eino_background_tasks t ON t.id=c.task_id`, v.ids, v.start.Add(-time.Minute).UTC().Format(time.RFC3339), v.end.Add(time.Minute).UTC().Format(time.RFC3339), extIDs, todayCandidates+1)
	if err != nil {
		return err
	}
	defer rows.Close()
	groups := make(map[string]TodayItem)
	for i := 0; rows.Next(); i++ {
		if i == todayCandidates {
			v.Partial = true
			break
		}
		item := TodayItem{Kind: "background", Group: "active"}
		var top, title, updated, resultErr string
		var blocked, waits, cancelled, rewound bool
		var permission string
		if err = rows.Scan(&item.Source, &item.Run, &item.Status, &item.Version, &blocked, &item.Root, &item.Node, &top, &title, &updated, &resultErr, &permission, &waits, &cancelled, &rewound); err != nil {
			v.Partial = true
			continue
		}
		item.At, err = time.Parse(time.RFC3339Nano, updated)
		if err != nil || item.Root == "" || top == "" {
			v.Partial = true
			continue
		}
		item.Key = "task/" + item.Source + "/" + item.Root + "/" + top
		item.Title = todayTitle(title)
		switch {
		case item.Status == "completed" || item.Status == "failed" || item.Status == "canceled":
			if rewound || item.At.Before(v.start) || !item.At.Before(v.end) {
				continue
			}
			item.Group = "result"
			// Child replies and error text are private to the task. The overview
			// can show the failure category and retry count without quoting either.
			if item.Status != "completed" {
				item.FailureKind, item.Retries = classifyTodayFailure(resultErr)
			}
		case blocked:
			item.Group, item.Status = "attention", "blocked"
		case item.Status == "suspended":
			item.Group = "attention"
		case item.Status == "running" && v.extPerms[item.Run] != "":
			item.Group, item.Status = "attention", "approval"
			permission = v.extPerms[item.Run]
		case item.Status == "waiting_input":
			switch {
			case permission != "[]":
				item.Group, item.Status = "attention", "approval"
			case waits:
				item.Status = "task_wait"
			case cancelled:
				item.Status = "cancelled_roles"
			default:
				item.Status = "refresh"
				v.Partial = true
			}
		case item.Status != "pending" && item.Status != "running":
			item.Status = "refresh"
			v.Partial = true
		}
		if item.Group == "attention" {
			v.track(item, permission)
		}
		if old, ok := groups[item.Key]; !ok || precedes(item, old) {
			groups[item.Key] = item
		}
	}
	for _, item := range groups {
		v.Items = append(v.Items, item)
	}
	return rows.Err()
}
