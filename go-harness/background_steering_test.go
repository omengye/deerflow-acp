package deerflow

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	hr "github.com/omengye/deerflow-acp/go-harness/internal/runtime"
)

func TestBackgroundTaskSteeringValidationAndPreferences(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()

	c, err := Open(ctx, Config{
		DataDir: t.TempDir(),
		Engine: engineFunc(func(context.Context, harness.RunRequest, harness.EventHandler, harness.PermissionHandler) (harness.RunResult, error) {
			return harness.RunResult{StopReason: "end_turn"}, nil
		}),
		DailyProactiveTokens: 1000,
		DailyProactiveCalls:  1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()

	// 1. Personal preferences default to card_only + busy_side_reply=false and
	// round-trip through personal.prefs.get / personal.prefs.set with revision checks.
	getPrefs := localManagementRequest("personal.prefs.get")
	v, err := c.ManageLocal(ctx, getPrefs)
	if err != nil {
		t.Fatal(err)
	}
	prefs := v.(hr.PersonalPreferences)
	if prefs.CompletionReport != hr.CompletionReportCardOnly || prefs.BusySideReply || prefs.Revision != 0 {
		t.Fatalf("unexpected default prefs: %+v", prefs)
	}

	setPrefs := localManagementFields("personal.prefs.set", map[string]string{"completion_report": hr.CompletionReportBriefSummary})
	setPrefs.Fields["busy_side_reply"] = json.RawMessage("true")
	setPrefs.Fields["expected_revision"] = json.RawMessage("0")
	v, err = c.ManageLocal(ctx, setPrefs)
	if err != nil {
		t.Fatal(err)
	}
	updated := v.(hr.PersonalPreferences)
	if updated.CompletionReport != hr.CompletionReportBriefSummary || !updated.BusySideReply || updated.Revision != 1 {
		t.Fatalf("unexpected updated prefs: %+v", updated)
	}
	// Stale revision must fail.
	if _, err := c.ManageLocal(ctx, setPrefs); err == nil {
		t.Fatal("expected stale revision error on personal.prefs.set")
	}

	// 2. Verify daily proactive limits wired onto runtime.Service.
	if c.service.DailyProactiveLimits != (budget.DailyLimits{MaxTokens: 1000, MaxModelCalls: 1}) {
		t.Fatalf("DailyProactiveLimits = %+v", c.service.DailyProactiveLimits)
	}

	// 3. Create attached root session and synthetic native/external/waiting/terminal
	// background task records to verify SubmitBackgroundSteering & TaskSteeringFeed.
	owner := hr.NewID()
	x, err := c.service.NewSession(ctx, owner, workDir)
	if err != nil {
		t.Fatal(err)
	}
	db := c.store.DB()
	execSQL := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	// Ensure background tables exist for synthetic test rows.
	execSQL(`CREATE TABLE IF NOT EXISTS harness_background_tree(task_id TEXT PRIMARY KEY,root_session_id TEXT,parent_task_id TEXT,depth INTEGER);
CREATE TABLE IF NOT EXISTS harness_background_bindings(task_id TEXT PRIMARY KEY,payload BLOB,blocked_reason TEXT DEFAULT '');
CREATE TABLE IF NOT EXISTS harness_background_specs(task_id TEXT PRIMARY KEY,child_session_id TEXT,input_id TEXT,contract TEXT,payload BLOB,binding BLOB);
CREATE TABLE IF NOT EXISTS eino_background_tasks(id TEXT PRIMARY KEY,executor_key TEXT,status TEXT,version INTEGER,payload BLOB);`)

	seedTask := func(taskID, status string, version int64, external bool) {
		spec := hr.BackgroundExecutionSpec{Version: 5, Parent: x}
		if external {
			spec.External = &hr.ExternalACPTask{Agent: "codex"}
		}
		specRaw, _ := json.Marshal(spec)
		bindingRaw, _ := json.Marshal(map[string]any{"RootBudgetID": "root-1", "TaskID": taskID})
		execSQL(`INSERT INTO harness_background_tree(task_id,root_session_id,parent_task_id,depth) VALUES(?,?, '', 1)`, taskID, x.ID)
		execSQL(`INSERT INTO harness_background_bindings(task_id,payload) VALUES(?,?)`, taskID, bindingRaw)
		execSQL(`INSERT INTO harness_background_specs(task_id,child_session_id,input_id,contract,payload,binding) VALUES(?,?,?,'c',?,?)`, taskID, x.ID, "in-"+taskID, specRaw, bindingRaw)
		execSQL(`INSERT INTO eino_background_tasks(id,executor_key,status,version,payload) VALUES(?,'native',?,?,?)`, taskID, status, version, `{}`)
	}
	seedTask("task-run", "running", 3, false)
	seedTask("task-wait", "waiting_input", 2, false)
	seedTask("task-done", "completed", 4, false)
	seedTask("task-ext", "running", 2, true)

	// Accepted on running native task + idempotent replay.
	rec, err := c.service.SubmitBackgroundSteering(ctx, owner, x.ID, harness.BackgroundSteeringRequest{
		TaskID: "task-run", ExpectedVersion: 3, RequestID: "req-1", Text: "skip tests and check logs",
	})
	if err != nil || rec.Status != "accepted" || rec.Sequence < 1 {
		t.Fatalf("expected accepted steering, got %+v err=%v", rec, err)
	}
	replay, err := c.service.SubmitBackgroundSteering(ctx, owner, x.ID, harness.BackgroundSteeringRequest{
		TaskID: "task-run", ExpectedVersion: 3, RequestID: "req-1", Text: "skip tests and check logs",
	})
	if err != nil || replay.Sequence != rec.Sequence || replay.Status != "accepted" {
		t.Fatalf("idempotent replay mismatch: %+v vs %+v (%v)", replay, rec, err)
	}

	// Lease-fenced TaskSteeringFeed reads pending row and transitions accepted -> applied.
	feed := c.service.TaskSteeringFeed(x.ID, "task-run", nil)
	pending, err := feed.Pending(ctx)
	if err != nil || !pending {
		t.Fatalf("expected pending=true, got %v err=%v", pending, err)
	}
	items, err := feed.Read(ctx, 0)
	if err != nil || len(items) != 1 || !strings.Contains(items[0].Text, "skip tests") {
		t.Fatalf("unexpected feed.Read: %+v err=%v", items, err)
	}
	if err := feed.Applied(ctx, []int64{items[0].Sequence}); err != nil {
		t.Fatal(err)
	}
	pending, err = feed.Pending(ctx)
	if err != nil || pending {
		t.Fatalf("expected pending=false after Applied, got %v err=%v", pending, err)
	}
	// Reading with cursor = items[0].Sequence returns empty (checkpoint recovery never duplicates).
	again, err := feed.Read(ctx, items[0].Sequence)
	if err != nil || len(again) != 0 {
		t.Fatalf("expected no duplicate items after cursor, got %+v err=%v", again, err)
	}

	// Rejections: waiting_input, completed, external, stale version, unknown task.
	for _, tc := range []struct {
		taskID string
		ver    int64
		reqID  string
		reason string
	}{
		{"task-wait", 2, "r-wait", "waiting_approval"},
		{"task-done", 4, "r-done", "task_ended"},
		{"task-ext", 2, "r-ext", "external_unsupported"},
		{"task-run", 99, "r-stale", "task_changed"},
		{"missing", 1, "r-missing", "task_not_found"},
	} {
		got, err := c.service.SubmitBackgroundSteering(ctx, owner, x.ID, harness.BackgroundSteeringRequest{
			TaskID: tc.taskID, ExpectedVersion: tc.ver, RequestID: tc.reqID, Text: "adjust",
		})
		if err != nil || got.Status != "rejected" || got.Reason != tc.reason {
			t.Fatalf("steering %s = %+v (err=%v), want rejected/%s", tc.taskID, got, err, tc.reason)
		}
	}

	// Cross-session/wrong-owner call must fail authorization.
	if _, err := c.service.SubmitBackgroundSteering(ctx, "wrong-owner", x.ID, harness.BackgroundSteeringRequest{
		TaskID: "task-run", ExpectedVersion: 3, RequestID: "r-unauth", Text: "hijack",
	}); err == nil {
		t.Fatal("expected unauthorized steering to fail")
	}
}
