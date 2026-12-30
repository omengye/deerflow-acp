package deerflow

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/runtime"
)

func TestPersonalHomeManagement(t *testing.T) {
	ctx := context.Background()
	cfg := Config{DataDir: t.TempDir(), Engine: engineFunc(func(context.Context, harness.RunRequest, harness.EventHandler, harness.PermissionHandler) (harness.RunResult, error) {
		t.Fatal("binding invoked foreground work")
		return harness.RunResult{}, nil
	})}
	c, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { c.Close() }()
	session, err := c.NewSession(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	get := localManagementRequest("personal.home.get")
	assertHome := func(want runtime.PersonalHome) {
		t.Helper()
		v, err := c.ManageLocal(ctx, get)
		got, ok := v.(runtime.PersonalHome)
		if ok && want.State == "ready" {
			if got.Session == nil || got.Session.CWD != session.CWD || got.Session.ApprovalMode != session.ApprovalMode {
				t.Fatalf("wrong session metadata: %+v", got.Session)
			}
			got.Session = nil
		}
		want.PastSessions = []runtime.PastSession{}
		want.TodaySupported = true
		if !ok || err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("home = %+v %v, want %+v", v, err, want)
		}
	}
	assertHome(runtime.PersonalHome{State: "unset"})
	legacy := localManagementFields("personal.home.set", map[string]string{"main_session_id": session.ID, "main_origin": "bot"})
	legacy.Fields["expected_revision"] = json.RawMessage("0")
	if _, err = c.ManageLocal(ctx, legacy); err == nil {
		t.Fatal("accepted local promotion")
	}
	set := localManagementFields("personal.topic.new", map[string]string{"cwd": session.CWD, "approval_mode": session.ApprovalMode})
	if _, err = c.ManageLocal(ctx, set); err == nil {
		t.Fatal("accepted missing revision")
	}
	set.Fields["expected_revision"] = json.RawMessage("0")
	set.Fields["approval_mode"] = json.RawMessage("\"team_controlled\"")
	if _, err = c.ManageLocal(ctx, set); err == nil {
		t.Fatal("accepted invalid approval")
	}
	set.Fields["approval_mode"], _ = json.Marshal(session.ApprovalMode)
	set.Fields["session_id"], _ = json.Marshal(session.ID)
	if _, err = c.ManageLocal(ctx, set); err == nil {
		t.Fatal("accepted arbitrary session")
	}
	delete(set.Fields, "session_id")
	v, err := c.ManageLocal(ctx, set)
	if err != nil {
		t.Fatal(err)
	}
	bound := v.(runtime.PersonalHome)
	if bound.MainOrigin != "bot" || bound.MainSessionID == session.ID || bound.MainSessionID == "" || bound.Revision != 1 || bound.Unused == nil || !*bound.Unused {
		t.Fatal(bound)
	}
	bound.Session = nil
	assertHome(bound)
	today := localManagementRequest("personal.today")
	for _, bad := range []string{"null", "-1", "1.1", "0"} {
		today.Fields["expected_revision"] = json.RawMessage(bad)
		if _, err = c.ManageLocal(ctx, today); err == nil {
			t.Fatal("accepted invalid/stale revision", bad)
		}
	}
	today.Fields["expected_revision"] = json.RawMessage("1")
	today.Fields["main_session_id"] = json.RawMessage(`"other"`)
	if _, err = c.ManageLocal(ctx, today); err == nil {
		t.Fatal("accepted scope injection")
	}
	delete(today.Fields, "main_session_id")
	today.Fields["timezone"] = json.RawMessage(`"Asia/Shanghai"`)
	v, err = c.ManageLocal(ctx, today)
	snap, ok := v.(runtime.PersonalToday)
	if err != nil || !ok || snap.Partial || snap.Timezone != "Asia/Shanghai" || len(snap.Items) > 0 || snap.Revision != 1 {
		t.Fatalf("today: %+v %v", v, err)
	}
	today.Fields["days"] = json.RawMessage("3")
	v, err = c.ManageLocal(ctx, today)
	snap, ok = v.(runtime.PersonalToday)
	if err != nil || !ok || snap.Days != 3 {
		t.Fatalf("today 3 days: %+v %v", v, err)
	}
	for _, badDays := range []string{"0", "8", "-1", `"3"`} {
		today.Fields["days"] = json.RawMessage(badDays)
		if _, err = c.ManageLocal(ctx, today); err == nil {
			t.Fatalf("accepted invalid days %s", badDays)
		}
	}
	delete(today.Fields, "days")
	c.Close()
	reopened, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	c = reopened
	assertHome(bound)
	if _, err = c.ManageLocal(ctx, set); err == nil {
		t.Fatal("accepted stale version")
	}
	for _, op := range []string{"personal.topic.resume", "personal.topic.rename", "personal.topic.delete"} {
		for _, id := range []string{session.ID, bound.MainSessionID} {
			invalid := localManagementFields(op, map[string]string{"session_id": id})
			invalid.Fields["expected_revision"] = json.RawMessage("1")
			if op == "personal.topic.rename" {
				invalid.Fields["title"] = json.RawMessage(`"test"`)
			}
			if _, err = c.ManageLocal(ctx, invalid); err == nil {
				t.Fatalf("%s accepted non-history", op)
			}
		}
	}
	assertHome(bound)
	set.Fields["expected_revision"] = json.RawMessage("1")
	next, err := c.ManageLocal(ctx, set)
	if err != nil {
		t.Fatal(err)
	}
	other := next.(runtime.PersonalHome)
	if len(other.PastSessions) != 1 || other.PastSessions[0].SessionID != bound.MainSessionID {
		t.Fatal(other)
	}
	rename := localManagementFields("personal.topic.rename", map[string]string{"session_id": bound.MainSessionID, "title": "New title"})
	rename.Fields["expected_revision"] = json.RawMessage("2")
	renamed, err := c.ManageLocal(ctx, rename)
	if err != nil || renamed.(runtime.PersonalHome).PastSessions[0].Session.Title != "New title" {
		t.Fatal(renamed, err)
	}
	resume := localManagementFields("personal.topic.resume", map[string]string{"session_id": bound.MainSessionID})
	resume.Fields["expected_revision"] = json.RawMessage("3")
	if _, err = c.ManageLocal(ctx, resume); err != nil {
		t.Fatal(err)
	}
	del := localManagementFields("personal.topic.delete", map[string]string{"session_id": other.MainSessionID})
	del.Fields["expected_revision"] = json.RawMessage("3")
	if _, err = c.ManageLocal(ctx, del); err == nil {
		t.Fatal("accepted stale history deletion")
	}
	del.Fields["expected_revision"] = json.RawMessage("4")
	if _, err = c.store.DB().ExecContext(ctx, "INSERT INTO harness_approvals(id,session_id,run_id,intent,decision,updated_at) VALUES('test-pending',?,'r',X'00','pending','')", other.MainSessionID); err != nil {
		t.Fatal(err)
	}
	if _, err = c.ManageLocal(ctx, del); err == nil {
		t.Fatal("deleted a topic with an unresolved approval")
	}
	if _, err = c.store.DB().ExecContext(ctx, "UPDATE harness_approvals SET decision='cancelled' WHERE id='test-pending'"); err != nil {
		t.Fatal(err)
	}
	if _, err = c.ManageLocal(ctx, del); err != nil {
		t.Fatal(err)
	}
	bound.Revision = 5
	assertHome(bound)
	// Archiving the Bot main session exposes archived state and allows explicit restore.
	if _, err = c.store.DB().ExecContext(ctx, `UPDATE harness_sessions SET archived_at='2026-12-01T00:00:00Z' WHERE id=?`, bound.MainSessionID); err != nil {
		t.Fatal(err)
	}
	assertHome(runtime.PersonalHome{Revision: 5, State: "archived"})
	restore := localManagementRequest("personal.home.restore")
	restore.Fields["expected_revision"] = json.RawMessage("5")
	if _, err = c.ManageLocal(ctx, restore); err != nil {
		t.Fatal("restore archived home:", err)
	}
	bound.Revision = 6
	assertHome(bound)
	if _, err = c.service.Store.ManagementSession(ctx, session.ID); err != nil {
		t.Fatal(err)
	}
}
