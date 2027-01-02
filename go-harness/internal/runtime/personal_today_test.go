package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/automation"
)

func TestTodayTaskGroups(t *testing.T) {
	s, _ := newSessionTestStore(t)
	ctx := context.Background()
	x, err := s.CreateSession(ctx, t.TempDir(), "test")
	if err != nil {
		t.Fatal(err)
	}
	x.ApprovalMode = harness.ApprovalAsk
	if err = s.SaveConfig(ctx, x); err != nil {
		t.Fatal(err)
	}
	if _, err = s.seedTopic(ctx, x.ID, 0); err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	insert := func(q string, a ...any) {
		t.Helper()
		if _, err := tx.Exec(q, a...); err != nil {
			t.Fatal(err)
		}
	}
	// Minimal indexes and metadata for synthetic trees. The integration test
	// TestPersonalHomeChildReuse also exercises the real scheduler and storage.
	insert(`CREATE TABLE harness_background_tree(task_id TEXT PRIMARY KEY,root_session_id TEXT,parent_task_id TEXT,depth INTEGER);
 CREATE INDEX tree_source ON harness_background_tree(root_session_id,task_id);
 CREATE TABLE harness_background_bindings(task_id TEXT PRIMARY KEY,payload BLOB,blocked_reason TEXT DEFAULT '');
 CREATE TABLE harness_background_continuation_links(task_id TEXT PRIMARY KEY,previous_task_id TEXT UNIQUE);
 CREATE TABLE harness_background_permission_intents(id TEXT PRIMARY KEY,task_id TEXT,version INTEGER,state TEXT);
 CREATE TABLE harness_background_role_cancellations(task_id TEXT,intent_id TEXT,intent_version INTEGER,task_version INTEGER);
 CREATE TABLE harness_background_wait_manifests(task_id TEXT PRIMARY KEY,state TEXT);`)
	now := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
	task := func(id, logical, parent, status string, depth int, at time.Time) {
		stamp := at.Format(time.RFC3339Nano)
		insert("INSERT INTO harness_background_tree VALUES(?,?,?,?)", id, x.ID, parent, depth)
		insert("INSERT INTO harness_background_bindings(task_id,payload) VALUES(?,json_object('RootBudgetID','r','InvocationID',?))", id, logical)
		insert("INSERT INTO eino_background_tasks(id,executor_key,status,version,payload) VALUES(?,'test',?,2,json_object('UpdatedAt',?,'Spec',json_object('Description','secret token'))) ", id, status, stamp)
		insert("INSERT INTO harness_runs(id,session_id,input_id,status,created_at,updated_at) VALUES(?,?,?,'waiting_input',?,?)", id, x.ID, id, stamp, stamp)
	}
	task("a", "root-a", "", "completed", 1, now)
	task("b", "child", "a", "running", 2, now)
	task("c", "grandchild", "b", "waiting_input", 3, now)
	task("d", "root-d", "", "waiting_input", 1, now)
	task("old", "root-d", "", "failed", 1, now)
	insert("INSERT INTO harness_background_continuation_links VALUES('d','old')")
	insert("INSERT INTO harness_background_wait_manifests VALUES('d','waiting'),('c','waiting')")
	insert("INSERT INTO harness_background_permission_intents VALUES('intent','c',1,'pending')")
	insert("INSERT INTO harness_inputs(id,run_id,content) VALUES('a','a','[]')")
	insert(`INSERT INTO harness_executions(run_id,session_id,input_id,status,version,attempt_id,attempt,root_budget_id,config,input_digest,manifest,created_at,updated_at)
 VALUES('a',?,'a','waiting_input',1,'attempt',1,'r','{}','','{"TaskWaits":[{}]}',?,?)`, x.ID, now.Format(time.RFC3339), now.Format(time.RFC3339))
	for i := 0; i < 1000; i++ {
		id := fmt.Sprint("old-", i)
		task(id, id, "", "completed", 1, now.AddDate(0, 0, -1))
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	snapshot := func() PersonalToday {
		t.Helper()
		snap, err := s.PersonalToday(ctx, 1, "UTC", now)
		if err != nil {
			t.Fatal(err)
		}
		return snap
	}
	snap := snapshot()
	if snap.Partial || len(snap.Items) != 2 || snap.Items[0].Node != "grandchild" || snap.Items[0].Status != "approval" || snap.Items[0].Title != "" || snap.Items[1].Status != "task_wait" || snap.ReminderKey == "" {
		t.Fatalf("wrong grouping: %+v", snap)
	}
	if _, err = s.db.Exec("INSERT INTO harness_background_role_cancellations VALUES('c','intent',1,2)"); err != nil {
		t.Fatal(err)
	}
	if got := snapshot(); got.ReminderKey != "" || got.Items[0].Group != "active" {
		t.Fatal("cancelled intent still prompts", got)
	}
	if _, err = s.db.Exec(`UPDATE harness_executions SET status='suspending';
	INSERT INTO harness_tool_receipts SELECT run_id,'call',session_id,'pending',1,'{}' FROM harness_executions;
	INSERT INTO harness_execution_intents VALUES('intent-a','a','call',1,'pending','sensitive-args','{}','','')`); err != nil {
		t.Fatal(err)
	}
	if got := snapshot(); got.ReminderKey != "" || got.Partial || len(got.Items) != 2 {
		t.Fatal("inline Auto review appeared as a foreground action", got)
	}
	if _, err = s.db.Exec("UPDATE harness_executions SET status='waiting_input'"); err != nil {
		t.Fatal(err)
	}
	current := snapshot()
	if current.OtherReminderKey != "" || current.ReminderKey == "" || current.Items[0].Status != "approval" || current.Items[0].Kind != "foreground" {
		t.Fatal("missed foreground confirmation", current)
	}
	if _, err = s.db.Exec("DELETE FROM harness_background_role_cancellations"); err != nil {
		t.Fatal(err)
	}
	if both := snapshot(); both.OtherReminderKey != snap.ReminderKey || both.ReminderKey == snap.ReminderKey {
		t.Fatal("hiding a foreground dialog changed the existing background reminder", both)
	}
	if _, err = s.db.Exec("UPDATE harness_execution_intents SET state='resolved'; UPDATE harness_executions SET status='running'"); err != nil {
		t.Fatal(err)
	}
	if got := snapshot(); got.ReminderKey != snap.ReminderKey || len(got.Items) != len(snap.Items) {
		t.Fatal("resolved foreground action left a reminder", got)
	}
	if _, err = s.db.Exec("INSERT INTO harness_background_role_cancellations VALUES('c','intent',1,2); UPDATE harness_executions SET status='waiting_input'; UPDATE harness_execution_intents SET state='pending',version=2"); err != nil {
		t.Fatal(err)
	}
	if snapshot().ReminderKey == current.ReminderKey {
		t.Fatal("new intent version suppressed")
	}
	if _, err = s.db.Exec("UPDATE harness_executions SET blocked_reason='secret details'"); err != nil {
		t.Fatal(err)
	}
	if got := snapshot(); got.Items[0].Status != "blocked" || got.Items[0].Node != "root/r" {
		t.Fatal("missing foreground", got)
	}
	tx, err = s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for i := 0; i < 100; i++ {
		id := fmt.Sprint("live-", i)
		task(id, id, "", "running", 1, now.AddDate(0, 0, -2))
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	before := time.Now()
	snap = snapshot()
	elapsed := time.Since(before)
	raw, _ := json.Marshal(snap)
	t.Logf("1000 terminal and 100 active: %s, %d bytes", elapsed, len(raw))
	if !snap.Partial || len(snap.Items) != 50 || snap.Items[0].Status != "blocked" || strings.Contains(string(raw), "secret") {
		t.Fatal("incorrect limit or redaction")
	}
}

func TestTodayCalendar(t *testing.T) {
	for _, d := range []struct {
		m          time.Month
		day, hours int
	}{{3, 8, 23}, {11, 1, 25}} {
		start, end, err := todayWindow("America/New_York", time.Date(2026, d.m, d.day, 16, 0, 0, 0, time.UTC))
		if err != nil || end.Sub(start) != time.Duration(d.hours)*time.Hour || end.Hour() != 0 {
			t.Fatal(start, end, err)
		}
	}
	for _, name := range []string{"Local", "Invalid/Zone", "../UTC"} {
		if _, _, err := todayWindow(name, time.Now()); !errors.Is(err, harness.ErrInvalidInput) {
			t.Fatal(name, err)
		}
	}
	for _, title := range []string{"Bearer abc", "password secret", "C:\\work", "abc\nxyz", "sk-secret", "shell --arg=1", "https://example.com", "C:drive", strings.Repeat("人", 57)} {
		if todayTitle(title) != "" {
			t.Fatal("unsafe name", title)
		}
	}
	for _, title := range []string{"agy: fix failing tests", "构建排查：检查昨日失败", "排查 main.go 构建失败", "Fix PR #42, update v1.2", "每日巡检、日志汇总"} {
		if todayTitle(title) != title {
			t.Fatalf("valid title rejected: %q -> %q", title, todayTitle(title))
		}
	}
}

func TestTodayLiveExternalPermissionAndRewoundFiltering(t *testing.T) {
	s, _ := newSessionTestStore(t)
	ctx := context.Background()
	x, err := s.CreateSession(ctx, t.TempDir(), "test")
	if err != nil {
		t.Fatal(err)
	}
	x.ApprovalMode = harness.ApprovalAsk
	if err = s.SaveConfig(ctx, x); err != nil {
		t.Fatal(err)
	}
	if _, err = s.seedTopic(ctx, x.ID, 0); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
	stamp := now.Format(time.RFC3339Nano)
	exec := func(q string, a ...any) {
		t.Helper()
		if _, err := s.db.Exec(q, a...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TABLE harness_background_tree(task_id TEXT PRIMARY KEY,root_session_id TEXT,parent_task_id TEXT,depth INTEGER);
 CREATE TABLE harness_background_bindings(task_id TEXT PRIMARY KEY,payload BLOB,blocked_reason TEXT DEFAULT '');
 CREATE TABLE harness_background_continuation_links(task_id TEXT PRIMARY KEY,previous_task_id TEXT UNIQUE);
 CREATE TABLE harness_background_permission_intents(id TEXT PRIMARY KEY,task_id TEXT,version INTEGER,state TEXT);
 CREATE TABLE harness_background_role_cancellations(task_id TEXT,intent_id TEXT,intent_version INTEGER,task_version INTEGER);
 CREATE TABLE harness_background_wait_manifests(task_id TEXT PRIMARY KEY,state TEXT);`)
	addTask := func(id, originRun, status, desc string) {
		exec("INSERT INTO harness_background_tree VALUES(?,?,?,1)", id, x.ID, "")
		exec("INSERT INTO harness_background_bindings(task_id,payload) VALUES(?,json_object('RootBudgetID','r','InvocationID',?,'OriginRunID',?))", id, id, originRun)
		exec("INSERT INTO eino_background_tasks(id,executor_key,status,version,payload) VALUES(?,'test',?,2,json_object('UpdatedAt',?,'Spec',json_object('Description',?)))", id, status, stamp, desc)
		exec("INSERT INTO harness_runs(id,session_id,input_id,status,created_at,updated_at) VALUES(?,?,?,'running',?,?)", id, x.ID, id, stamp, stamp)
	}
	// External task is still "running" in SQLite while blocked in externalPermissions.
	addTask("ext-1", "run-live", "running", "agy: fix tests")
	// Rewound turn's completed background task and stale foreground execution.
	addTask("rewound-bg", "run-rewound", "completed", "旧结果不应出现")
	exec("INSERT INTO harness_runs(id,session_id,input_id,status,created_at,updated_at) VALUES('run-rewound',?,'in-rewound','unknown',?,?)", x.ID, stamp, stamp)
	exec("INSERT INTO harness_inputs(id,run_id,content) VALUES('in-rewound','run-rewound','[]')")
	exec(`INSERT INTO harness_executions(run_id,session_id,input_id,status,version,attempt_id,attempt,root_budget_id,config,input_digest,manifest,created_at,updated_at)
 VALUES('run-rewound',?,'in-rewound','unknown',1,'attempt',1,'r-old','{}','','{}',?,?)`, x.ID, stamp, stamp)
	exec(`INSERT INTO harness_conversation_turns(session_id,event_id,turn_id,run_id,native_sequence,event_sequence,ordinal,active)
 VALUES(?,'ev-old','turn-old','run-rewound',1,1,1,0)`, x.ID)

	snap, err := s.PersonalTodayWithLive(ctx, 1, "UTC", now, map[string]string{"ext-1": "acp/perm-1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Items) != 1 || snap.Items[0].Run != "ext-1" || snap.Items[0].Group != "attention" || snap.Items[0].Status != "approval" || snap.Items[0].Title != "agy: fix tests" || snap.ReminderKey == "" {
		t.Fatalf("unexpected live external / rewound snapshot: %+v", snap)
	}
	// A new external permission ID changes ReminderKey; clearing it returns the task to active.
	snap2, err := s.PersonalTodayWithLive(ctx, 1, "UTC", now, map[string]string{"ext-1": "acp/perm-2"})
	if err != nil || snap2.ReminderKey == "" || snap2.ReminderKey == snap.ReminderKey {
		t.Fatalf("new external permission did not rotate reminder key: %+v %v", snap2, err)
	}
	snap3, err := s.PersonalTodayWithLive(ctx, 1, "UTC", now, nil)
	if err != nil || len(snap3.Items) != 1 || snap3.Items[0].Group != "active" || snap3.ReminderKey != "" {
		t.Fatalf("cleared external permission still prompting: %+v %v", snap3, err)
	}

	// The overview has no authority to display raw output from the child.
	exec(`UPDATE eino_background_tasks SET status='failed',
		payload=json_set(payload,'$.ResultError','[Failed after 3 retries] HTTP 429: private child detail')
		WHERE id='ext-1'`)
	failed, err := s.PersonalToday(ctx, 1, "UTC", now)
	if err != nil || len(failed.Items) != 1 || failed.Items[0].FailureKind != "rate_limit" ||
		failed.Items[0].Retries != 3 || failed.Items[0].Summary != "" {
		t.Fatalf("expected only classified failure metadata: %+v %v", failed, err)
	}
}

func TestPersonalTodayScopeAndBoundary(t *testing.T) {
	s, _ := newSessionTestStore(t)
	ctx := context.Background()
	dir := t.TempDir()
	exec := func(q string, a ...any) {
		t.Helper()
		if _, err := s.db.Exec(q, a...); err != nil {
			t.Fatal(err)
		}
	}
	add := func() string {
		x, err := s.CreateSession(ctx, dir, "test")
		if err != nil {
			t.Fatal(err)
		}
		x.ApprovalMode = harness.ApprovalAsk
		if err = s.SaveConfig(ctx, x); err != nil {
			t.Fatal(err)
		}
		return x.ID
	}
	past, main, local := add(), add(), add()
	if _, err := s.seedTopic(ctx, past, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.seedTopic(ctx, main, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := automation.New(ctx, s.db, nil); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 3, 8, 18, 0, 0, 0, time.UTC)
	start, end, _ := todayWindow("America/New_York", now)
	view := func() PersonalToday {
		t.Helper()
		x, err := s.PersonalToday(ctx, 2, "America/New_York", now)
		if err != nil {
			t.Fatal(err)
		}
		return x
	}
	for _, p := range []struct{ id, kind, session, workspace string }{
		{"a", "desktop", past, dir}, {"b", "desktop", main, dir}, {"c", "desktop", local, dir}, {"d", "wechat", main, dir}, {"e", "desktop", main, dir + "-bad"},
	} {
		spec, _ := json.Marshal(automation.Spec{ID: p.id, Name: "每日检查", Prompt: "secret-body", Workspace: dir, Source: &automation.Source{Kind: p.kind, Workspace: p.workspace, SessionID: p.session}})
		exec("INSERT INTO harness_schedules(id,spec,paused,next_ms) VALUES(?,?,0,0)", p.id, spec)
	}
	occ := func(id, plan, status, delivery string, when time.Time) {
		exec(`INSERT INTO harness_schedule_occurrences(id,schedule_id,due_ms,status,notify_state,session_id,text) VALUES(?,?,?,?,?,'shared','secret-body')`, id, plan, when.UnixMilli(), status, delivery)
	}
	occ("deleted", "a", "completed", "", now)
	exec("UPDATE harness_schedule_occurrences SET history_deleted=1 WHERE id='deleted'")
	occ("first", "a", "completed", "enqueue_failed", start)
	occ("last", "a", "completed", "suppressed", end.Add(-time.Millisecond))
	occ("outside", "a", "failed", "", end)
	occ("yesterday", "a", "completed", "", start.Add(-time.Millisecond))
	occ("check", "b", "unknown", "", start.Add(-time.Hour))
	occ("live", "b", "running", "", start.Add(-2*time.Hour))
	for _, id := range []string{"c", "d", "e"} {
		occ(id, id, "unknown", "", now)
	}
	for i := 0; i < 110; i++ {
		occ(fmt.Sprint(i), "c", "completed", "", now.Add(time.Duration(i+1)*time.Second))
	}
	x := view()
	if len(x.Items) != 4 || x.Partial || x.Day != "2026-03-08" || x.Items[0].Occurrence != "check" || x.Items[1].Group != "active" || x.Items[2].Source != past || x.Items[2].Status != "completed" || x.Items[2].Delivery != "enqueue_failed" || x.Items[3].Group != "quiet" || len(x.ReminderKey) != 24 {
		t.Fatalf("%+v", x)
	}
	raw, _ := json.Marshal(x)
	if strings.Contains(string(raw), "secret-body") || strings.Contains(string(raw), "shared") || strings.Contains(string(raw), local) {
		t.Fatal("leak")
	}
	exec("UPDATE harness_schedule_occurrences SET notify_state='delivered' WHERE id='first'")
	if x.ReminderKey != view().ReminderKey {
		t.Fatal("delivery caused a second reminder")
	}
	exec("UPDATE harness_schedule_occurrences SET status='failed' WHERE id='check'")
	exec("UPDATE harness_schedules SET paused=1,pause_reason='needs_attention' WHERE id='b'")
	if got := view(); got.ReminderKey == "" || got.Items[0].Occurrence != "check" || got.Items[0].Status != "failed" || got.Items[0].Group != "attention" {
		t.Fatal("failed schedule requires intervention until resumed", got)
	}
	exec("UPDATE harness_schedules SET paused=0,pause_reason='' WHERE id='b'")
	if view().ReminderKey != "" {
		t.Fatal("old failure is still prompting")
	}
	for i := 0; i < 240; i++ {
		occ(fmt.Sprint("more", i), "a", "completed", "", now.Add(time.Duration(i+1)*time.Second))
	}
	x = view()
	if !x.Partial || len(x.Items) != todayLimit || x.Items[0].Occurrence != "live" {
		t.Fatal("unbounded or missing live work")
	}
	if _, _, err := s.purgeSession(ctx, main, false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PersonalToday(ctx, 2, "UTC", now); !errors.Is(err, ErrHomeChanged) {
		t.Fatal(err)
	}
	if x, err := s.PersonalToday(ctx, 3, "UTC", now); err != nil || len(x.Items) != 0 || x.ReminderKey != "" {
		t.Fatal(x, err)
	}
}

func TestTodayGistFailureClassificationAndMultiDay(t *testing.T) {
	if got := todayGist("# Summary\n好的，结论：全部 42 个测试通过。"); got != "全部 42 个测试通过。" {
		t.Fatalf("unexpected gist: %q", got)
	}
	if got := todayGist("先说结论：\n- 修复了超时重试问题"); got != "修复了超时重试问题" {
		t.Fatalf("unexpected lead-in gist: %q", got)
	}
	for _, unsafe := range []string{
		"Bearer sk-abc123456",
		"password is 123",
		"secret-body",
		"See https://internal.example.com/report",
		"Failed at /Users/alice/private/file.go",
		`Failed at C:\Users\alice\file.go`,
	} {
		if got := todayGist(unsafe); got != "" {
			t.Fatalf("unsafe gist leaked for %q: %q", unsafe, got)
		}
	}
	for _, tc := range []struct {
		err     string
		kind    string
		retries int
	}{
		{"[Failed after 3 retries] HTTP 429 rate limit exceeded", "rate_limit", 3},
		{"Failed after 2 attempts: insufficient quota on account", "quota", 2},
		{"HTTP 401 unauthorized invalid api key", "auth", 0},
		{"context deadline exceeded: dial tcp timed out", "network", 0},
		{"HTTP 503 service unavailable overloaded", "overloaded", 0},
		{"shared tokens budget exhausted", "budget", 0},
		{"execution explicitly cancelled", "cancelled", 0},
	} {
		kind, retries := classifyTodayFailure(tc.err)
		if kind != tc.kind || retries != tc.retries {
			t.Fatalf("classifyTodayFailure(%q) = (%q, %d), want (%q, %d)", tc.err, kind, retries, tc.kind, tc.retries)
		}
	}
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	start3, end3, err := todayWindowDays("UTC", 3, now)
	if err != nil || start3.Format(time.DateOnly) != "2026-12-26" || end3.Format(time.DateOnly) != "2026-12-29" {
		t.Fatalf("unexpected 3-day window: %v .. %v (%v)", start3, end3, err)
	}
	if _, _, err := todayWindowDays("UTC", 8, now); !errors.Is(err, harness.ErrInvalidInput) {
		t.Fatalf("expected error for days=8, got %v", err)
	}
}

func TestPersonalTodayScheduleNeedsAttentionAndBotRoute(t *testing.T) {
	s, _ := newSessionTestStore(t)
	ctx := context.Background()
	dir := t.TempDir()
	main, err := s.CreateSession(ctx, dir, "test")
	if err != nil {
		t.Fatal(err)
	}
	main.ApprovalMode = harness.ApprovalAuto
	if err = s.SaveConfig(ctx, main); err != nil {
		t.Fatal(err)
	}
	if _, err = s.seedTopic(ctx, main.ID, 0); err != nil {
		t.Fatal(err)
	}
	sched, err := automation.New(ctx, s.db, func(context.Context, automation.Spec, func(string) error) (automation.Outcome, error) {
		return automation.Outcome{Status: "completed"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = sched
	now := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	specRaw, _ := json.Marshal(automation.Spec{
		ID:           "sched-bot",
		Name:         "构建检查",
		Workspace:    t.TempDir(), // distinct workspace, explicitly routed to bot_current
		Prompt:       "check",
		Kind:         "interval",
		EverySeconds: 3600,
		Timezone:     "UTC",
		Approval:     harness.ApprovalAuto,
		Notify: &automation.NotificationTarget{
			Channel:      "desktop",
			Account:      "local",
			Conversation: "bot_current",
			Sender:       "desktop",
		},
	})
	if _, err = s.db.ExecContext(ctx, `INSERT INTO harness_schedules(id,spec,paused,next_ms) VALUES('sched-bot',?,0,?)`, specRaw, now.Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.ExecContext(ctx, `INSERT INTO harness_schedule_occurrences(id,schedule_id,due_ms,status,session_id,text,attention_reason) VALUES('occ-attn','sched-bot',?,'needs_attention','run-sess','HTTP 429 rate limit exceeded','error:HTTP 429')`, now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	snap, err := s.PersonalToday(ctx, 1, "UTC", now)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Items) != 1 {
		t.Fatalf("expected 1 bot_current schedule item, got: %+v", snap.Items)
	}
	item := snap.Items[0]
	if item.Source != main.ID || item.Status != "needs_attention" || item.Group != "attention" || item.FailureKind != "rate_limit" || item.Summary == "" {
		t.Fatalf("unexpected needs_attention schedule item: %+v", item)
	}
}
