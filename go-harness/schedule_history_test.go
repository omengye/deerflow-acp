package deerflow

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/automation"
)

func TestScheduleHistoryManagement(t *testing.T) {
	ctx := t.Context()
	c, err := Open(ctx, Config{
		DataDir: t.TempDir(),
		Engine: engineFunc(func(context.Context, harness.RunRequest, harness.EventHandler, harness.PermissionHandler) (harness.RunResult, error) {
			t.Error("history operation triggered a run")
			return harness.RunResult{}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	body := strings.Repeat("结果", 600)
	now := time.Now().UnixMilli()
	if _, err = c.store.DB().ExecContext(ctx, `INSERT INTO harness_schedule_occurrences
(id,schedule_id,due_ms,status,triage_state,text) VALUES
 ('first','job',?,'completed','archived','earlier'),
 ('second','job',?,'completed','archived',?)`, now-1, now, body); err != nil {
		t.Fatal(err)
	}
	call := func(req map[string]any) any {
		t.Helper()
		res, err := scheduleManageTest(t, c, req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	snap := call(map[string]any{"operation": "schedule.snapshot"}).(map[string]any)
	if snap["status"].(map[string]any)["history_version"] != 1 {
		t.Fatal(snap["status"])
	}
	page := call(map[string]any{"operation": "schedule.history.page", "id": "job", "bucket": "archived", "limit": 1}).(map[string]any)
	items := page["items"].([]automation.Occurrence)
	if len(items) != 1 || items[0].ID != "second" || items[0].Outcome.Text != scheduleSummary(body) || page["has_more"] != true {
		t.Fatal(page)
	}
	old := call(map[string]any{"operation": "schedule.history"}).([]automation.Occurrence)
	if len(old) != 2 || old[0].Outcome.Text != body {
		t.Fatal(old)
	}
	for _, req := range []map[string]any{
		{"operation": "schedule.history.delete"},
		{"operation": "schedule.history.delete", "id": "job"},
		{"operation": "schedule.history.delete", "ids": []string{"first", "missing"}},
		{"operation": "schedule.history.page", "action": "delete"},
	} {
		if _, err := scheduleManageTest(t, c, req); err == nil {
			t.Fatal(req)
		}
	}
	if got := call(map[string]any{"operation": "schedule.history.delete", "ids": []string{"second"}}).(map[string]any); got["deleted"] != int64(1) {
		t.Fatal(got)
	}
	page = call(map[string]any{"operation": "schedule.history.page", "before_id": "second"}).(map[string]any)
	if rows := page["items"].([]automation.Occurrence); len(rows) != 1 || rows[0].ID != "first" || page["has_more"] != false {
		t.Fatal(page)
	}
	if _, err := scheduleManageTest(t, c, map[string]any{"operation": "schedule.occurrence.events", "id": "second"}); err == nil {
		t.Fatal("deleted history still visible in details")
	}
}
