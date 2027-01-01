package deerflow

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/automation"
	"github.com/omengye/deerflow-acp/go-harness/internal/localhost"
	hr "github.com/omengye/deerflow-acp/go-harness/internal/runtime"
)

func TestScheduleManagementRunsThroughNativeServiceAndPersists(t *testing.T) {
	ctx := context.Background()
	calls := 0
	cfg := Config{DataDir: t.TempDir(), Engine: engineFunc(func(ctx context.Context, r harness.RunRequest, emit harness.EventHandler, _ harness.PermissionHandler) (harness.RunResult, error) {
		calls++
		if r.Session.ApprovalMode != harness.ApprovalAuto {
			t.Error("schedule did not persist explicit default Auto")
		}
		if r.RootBudgetID == "" {
			t.Error("unmetered dispatch")
		}
		return harness.RunResult{StopReason: "end_turn"}, emit(ctx, harness.RunEvent{Kind: "text_delta", Text: "verified result"})
	})}
	c, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	request := map[string]any{"operation": "schedule.create", "spec": automation.Spec{Name: "test", Workspace: t.TempDir(), Prompt: "Inspect workspace", Kind: "once", At: time.Now().Add(time.Hour)}}
	raw, _ := json.Marshal(request)
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(raw, &fields)
	value, err := c.ManageLocal(ctx, localhost.ManagementRequest{Operation: "schedule.create", Fields: fields})
	if err != nil {
		c.Close()
		t.Fatal(err)
	}
	created := value.(automation.Schedule)
	if err = c.scheduler.Tick(ctx, time.Now().Add(2*time.Hour)); err != nil {
		c.Close()
		t.Fatal(err)
	}
	h, err := c.scheduler.History(ctx, created.Spec.ID)
	if err != nil || len(h) != 1 || h[0].Outcome.Status != "completed" || h[0].Outcome.Text != "verified result" || h[0].Outcome.SessionID == "" {
		c.Close()
		t.Fatal(h, err)
	}
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}
	c, err = Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err = c.scheduler.Tick(ctx, time.Now().Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatal("completed occurrence replayed", calls)
	}
	bad := localhost.ManagementRequest{Operation: "schedule.list", Fields: map[string]json.RawMessage{"operation": json.RawMessage(`"schedule.list"`), "token": json.RawMessage(`"untrusted"`)}}
	if _, err = c.ManageLocal(ctx, bad); err == nil {
		t.Fatal("unknown management field accepted")
	}
}

func TestScheduleTimingManagementContract(t *testing.T) {
	ctx := context.Background()
	c, err := Open(ctx, Config{DataDir: t.TempDir(), Engine: engineFunc(func(context.Context, harness.RunRequest, harness.EventHandler, harness.PermissionHandler) (harness.RunResult, error) {
		t.Error("management operations must not invoke a model")
		return harness.RunResult{StopReason: "end_turn"}, nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	call := func(input map[string]any) (any, error) {
		raw, _ := json.Marshal(input)
		var fields map[string]json.RawMessage
		_ = json.Unmarshal(raw, &fields)
		return c.ManageLocal(ctx, localhost.ManagementRequest{Operation: input["operation"].(string), Fields: fields})
	}
	checkError := func(input map[string]any, code string) {
		t.Helper()
		_, err := call(input)
		var management *localhost.ManagementError
		if !errors.As(err, &management) || management.Code != code {
			t.Fatalf("wanted %s, got %v", code, err)
		}
	}
	prompt := strings.Repeat("unchanged prompt ", 900)
	created, err := call(map[string]any{"operation": "schedule.create", "spec": automation.Spec{Name: "UI test", Workspace: t.TempDir(), Prompt: prompt, Kind: "interval", EverySeconds: 3600, Approval: "ask"}})
	if err != nil {
		t.Fatal(err)
	}
	v := created.(automation.Schedule)
	timing := map[string]any{"kind": "cron", "cron": "0 9 * * 1-5", "timezone": "Asia/Shanghai"}
	preview, err := call(map[string]any{"operation": "schedule.preview", "timing": timing})
	if err != nil || preview.(automation.Preview).NextLocal == "" {
		t.Fatal(preview, err)
	}
	checkError(map[string]any{"operation": "schedule.delete", "id": v.Spec.ID}, "invalid_request")
	checkError(map[string]any{"operation": "schedule.pause", "id": v.Spec.ID, "expected_revision": 1}, "invalid_request")
	checkError(map[string]any{"operation": "schedule.reschedule", "id": v.Spec.ID, "expected_revision": 1, "timing": map[string]any{"kind": "interval", "every_seconds": 600, "approval": "full_access"}}, "invalid_request")
	checkError(map[string]any{"operation": "schedule.reschedule", "id": v.Spec.ID, "expected_revision": 1, "timing": map[string]any{"kind": "once", "at": "2026-12-01T09:00:00"}}, "invalid_request")
	changed, err := call(map[string]any{"operation": "schedule.reschedule", "id": v.Spec.ID, "expected_revision": 1, "timing": timing})
	if err != nil {
		t.Fatal(err)
	}
	updated := changed.(automation.Schedule)
	if updated.Revision != 2 || updated.Spec.Approval != "ask" || updated.Spec.Prompt != prompt || updated.Spec.Workspace != v.Spec.Workspace {
		t.Fatal("timing edit changed task authority", updated)
	}
	checkError(map[string]any{"operation": "schedule.reschedule", "id": v.Spec.ID, "expected_revision": 1, "timing": timing}, "conflict")
	checkError(map[string]any{"operation": "schedule.delete", "id": "missing", "expected_revision": 1}, "not_found")
	snapshot, err := call(map[string]any{"operation": "schedule.snapshot", "id": v.Spec.ID})
	if err != nil {
		t.Fatal(err)
	}
	data := snapshot.(map[string]any)
	rows := data["items"].([]automation.Schedule)
	if len(rows) != 1 || rows[0].Revision != 2 || len(rows[0].Spec.Prompt) > 515 || data["status"].(map[string]any)["reschedule_version"] != 1 {
		t.Fatal(data)
	}
	if _, err = call(map[string]any{"operation": "schedule.pause", "id": v.Spec.ID, "expected_revision": 2, "paused": true}); err != nil {
		t.Fatal(err)
	}
	if _, err = call(map[string]any{"operation": "schedule.delete", "id": v.Spec.ID, "expected_revision": 3}); err != nil {
		t.Fatal(err)
	}
}

func TestScheduleExplicitGrantsSurviveRescheduleAndReopen(t *testing.T) {
	for _, approval := range []string{"auto", "ask", "full_access"} {
		t.Run(approval, func(t *testing.T) {
			ctx := context.Background()
			calls := 0
			cfg := Config{DataDir: t.TempDir(), Engine: engineFunc(func(_ context.Context, r harness.RunRequest, _ harness.EventHandler, _ harness.PermissionHandler) (harness.RunResult, error) {
				calls++
				if r.Session.ApprovalMode != approval {
					t.Errorf("got permission %q, want %q", r.Session.ApprovalMode, approval)
				}
				return harness.RunResult{StopReason: "end_turn"}, nil
			})}
			c, err := Open(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			v, err := c.scheduler.Create(ctx, automation.Spec{Name: "preserve grant", Workspace: t.TempDir(), Prompt: "inspect", Kind: "once", At: time.Now().Add(time.Hour), Approval: approval})
			if err != nil {
				c.Close()
				t.Fatal(err)
			}
			_, err = c.scheduler.Reschedule(ctx, v.Spec.ID, v.Revision, automation.Timing{Kind: "once", At: time.Now().Add(2 * time.Hour)}, false)
			if err != nil {
				c.Close()
				t.Fatal(err)
			}
			if err = c.Close(); err != nil {
				t.Fatal(err)
			}
			c, err = Open(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if err = c.scheduler.Tick(ctx, time.Now().Add(90*time.Minute)); err != nil || calls != 0 {
				t.Fatal("old timing fired", calls, err)
			}
			if err = c.scheduler.Tick(ctx, time.Now().Add(3*time.Hour)); err != nil || calls != 1 {
				t.Fatal(calls, err)
			}
		})
	}
}

func TestScheduleUpdateRunNowAndSessionReuseThroughClient(t *testing.T) {
	ctx := context.Background()
	var sessions []string
	c, err := Open(ctx, Config{DataDir: t.TempDir(), Engine: engineFunc(func(ctx context.Context, r harness.RunRequest, emit harness.EventHandler, _ harness.PermissionHandler) (harness.RunResult, error) {
		sessions = append(sessions, r.Session.ID)
		return harness.RunResult{StopReason: "end_turn"}, emit(ctx, harness.RunEvent{Kind: "text_delta", Text: "ok"})
	})})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	call := func(input map[string]any) (any, error) {
		raw, _ := json.Marshal(input)
		var fields map[string]json.RawMessage
		_ = json.Unmarshal(raw, &fields)
		return c.ManageLocal(ctx, localhost.ManagementRequest{Operation: input["operation"].(string), Fields: fields})
	}
	created, err := call(map[string]any{"operation": "schedule.create", "spec": automation.Spec{Name: "daily", Workspace: t.TempDir(), Prompt: "first", Kind: "cron", Cron: "0 9 * * *", Timezone: "UTC", Approval: "ask"}})
	if err != nil {
		t.Fatal(err)
	}
	v := created.(automation.Schedule)
	if _, err = call(map[string]any{"operation": "schedule.update", "id": v.Spec.ID, "expected_revision": v.Revision, "patch": map[string]any{"name": "daily", "unknown": true}}); err == nil {
		t.Fatal("unknown patch field accepted")
	}
	updated, err := call(map[string]any{"operation": "schedule.update", "id": v.Spec.ID, "expected_revision": v.Revision, "patch": map[string]any{"prompt": "second", "reuse_session": true}})
	if err != nil {
		t.Fatal(err)
	}
	v = updated.(automation.Schedule)
	if v.Spec.Prompt != "second" || !v.Spec.ReuseSession || v.Spec.Approval != "ask" {
		t.Fatal(v.Spec)
	}
	for range 2 {
		requested, err := call(map[string]any{"operation": "schedule.run", "id": v.Spec.ID, "expected_revision": v.Revision})
		if err != nil {
			t.Fatal(err)
		}
		v = requested.(automation.Schedule)
		if err = c.scheduler.Tick(ctx, time.Now()); err != nil {
			t.Fatal(err)
		}
		if v, err = c.scheduler.Get(ctx, v.Spec.ID); err != nil {
			t.Fatal(err)
		}
	}
	if len(sessions) != 2 || sessions[0] != sessions[1] {
		t.Fatal("reuse_session did not continue the completed session", sessions)
	}
	if v.Last.Outcome.Status != "completed" || v.Last.Trigger != "manual" || v.Paused {
		t.Fatal(v)
	}
	status := c.scheduler.Status().(map[string]any)
	if status["update_version"] != 1 || status["default_timezone"] == "" {
		t.Fatal(status)
	}
}

func TestScheduleAutoHighRiskWaitsAndRemembersOnlyItsOwnApproval(t *testing.T) {
	runScheduleApproval(t, EngineEino)
}

func TestBuiltinEngineScheduleApproval(t *testing.T) {
	runScheduleApproval(t, EngineADK)
}

func runScheduleApproval(t *testing.T, engine string) {
	ctx := t.Context()
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Stream bool `json:"stream"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		if calls.Add(1)%2 == 1 {
			skillToolResponse(w, req.Stream, "write_file", `{"path":".env.test","content":"fixture"}`, "")
		} else {
			skillToolResponse(w, req.Stream, "", "", "done")
		}
	}))
	defer provider.Close()
	c, err := Open(ctx, Config{NewSessionEngine: engine, DataDir: t.TempDir(), Provider: "openai", Model: "fixture", APIKey: "fixture", BaseURL: provider.URL + "/v1", DisableSubagents: true})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	dir := t.TempDir()
	target := filepath.Join(dir, ".env.test")
	create := func(name string) automation.Schedule {
		item, err := c.scheduler.Create(ctx, automation.Spec{Name: name, Workspace: dir, Prompt: "Save the fixture", Kind: "once", At: time.Now().Add(time.Hour)})
		if err != nil || item.Spec.Approval != harness.ApprovalAuto {
			t.Fatal(item.Spec.Approval, err)
		}
		return item
	}
	tick := func(id, status string) string {
		if err := c.scheduler.Tick(ctx, time.Now().Add(2*time.Hour)); err != nil {
			t.Fatal(err)
		}
		history, err := c.scheduler.History(ctx, id)
		if err != nil || len(history) == 0 || history[0].Outcome.Status != status {
			t.Fatal(history, err)
		}
		return history[0].Outcome.SessionID
	}
	item := create("first")
	session := tick(item.Spec.ID, "needs_attention")
	if _, err = os.Stat(target); !os.IsNotExist(err) {
		t.Fatal("sensitive write ran without review", err)
	}
	x, err := c.LoadSession(ctx, session, dir, false, nil)
	if err != nil || x.AutomationScope != "schedule:"+item.Spec.ID {
		t.Fatal(x.AutomationScope, err)
	}
	if _, err = c.SetConfigOption(ctx, session, "approval", harness.ApprovalFullAccess); err == nil {
		t.Fatal("desktop session bypassed schedule permissions")
	}
	state, err := c.Execution(ctx, session, "")
	if err != nil || state.Status != harness.ExecutionWaitingInput {
		t.Fatal(state.Status, err)
	}
	confirmed := 0
	result, err := c.ResumeExecution(hr.WithWorkspaceApprovals(ctx), session, harness.ResumeExecutionRequest{RunID: state.RunID, ExpectedVersion: state.Version}, nil, func(_ context.Context, p harness.PermissionRequest) (harness.PermissionDecision, error) {
		confirmed++
		if !p.CanRememberWorkspace || p.ToolName != "write_file" {
			t.Errorf("unexpected approval %v for %s", p.CanRememberWorkspace, p.ToolName)
		}
		return harness.AllowWorkspace, nil
	})
	if err != nil || result.StopReason != "end_turn" || confirmed != 1 {
		t.Fatal(result.StopReason, confirmed, err)
	}
	if err = os.Remove(target); err != nil {
		t.Fatal(err)
	}
	item, err = c.scheduler.Get(ctx, item.Spec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.scheduler.RunNow(ctx, item.Spec.ID, item.Revision); err != nil {
		t.Fatal(err)
	}
	tick(item.Spec.ID, "completed")
	if err = os.Remove(target); err != nil {
		t.Fatal(err)
	}
	other := create("second")
	tick(other.Spec.ID, "needs_attention")
	if _, err = os.Stat(target); !os.IsNotExist(err) {
		t.Fatal("another schedule inherited an approval", err)
	}
}

func TestScheduleRechecksAuthorityBeforeEachEffect(t *testing.T) {
	ctx := t.Context()
	c, err := Open(ctx, Config{DataDir: t.TempDir(), Engine: engineFunc(func(context.Context, harness.RunRequest, harness.EventHandler, harness.PermissionHandler) (harness.RunResult, error) {
		t.Fatal("unexpected engine call")
		return harness.RunResult{}, nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	v, err := c.scheduler.Create(ctx, automation.Spec{Name: "revocable", Workspace: t.TempDir(), Prompt: "inspect", Kind: "once", At: time.Now().Add(time.Hour), Approval: harness.ApprovalFullAccess})
	if err != nil {
		t.Fatal(err)
	}
	x := harness.Session{ID: hr.NewID(), CWD: v.Spec.Workspace, ApprovalMode: v.Spec.Approval, SessionSelection: harness.SessionSelection{AutomationScope: "schedule:" + v.Spec.ID}}
	check := func(ok bool) {
		t.Helper()
		tx, err := c.store.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		err = c.service.Store.CheckAutomationTx(ctx, tx, x)
		if (err == nil) != ok || err != nil && !errors.Is(err, harness.ErrPermissionDenied) {
			t.Fatal("schedule access", ok, err)
		}
	}
	check(true)
	mode := harness.ApprovalAuto
	v, err = c.scheduler.Update(ctx, v.Spec.ID, v.Revision, automation.Patch{Approval: &mode})
	if err != nil {
		t.Fatal(err)
	}
	check(false)
	x.ApprovalMode = mode
	check(true)
	source, err := c.scheduleSource(ctx, harness.RunRequest{Session: x, RunID: hr.NewID()})
	if err != nil || !errors.Is(c.authorizeScheduleSource(ctx, source, true), harness.ErrPermissionDenied) {
		t.Fatal("missing source became desktop", source.Kind, err)
	}
	if err = c.scheduler.Delete(ctx, v.Spec.ID, v.Revision); err != nil {
		t.Fatal(err)
	}
	check(false)
}

func TestScheduleReuseBindsOnlyTheAdmittedRun(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "note.txt"), []byte("example"), 0600); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Stream bool }
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Error(err)
			return
		}
		switch calls.Add(1) {
		case 1:
			skillToolResponse(w, in.Stream, "", "", "first run")
		case 2:
			skillToolResponse(w, in.Stream, "read_file", `{"path":"note.txt"}`, "", "read-second")
		default:
			skillToolResponse(w, in.Stream, "", "", "second run")
		}
	}))
	defer provider.Close()
	cfg := Config{DataDir: t.TempDir(), Provider: "openai", Model: "fixture", APIKey: "fixture", BaseURL: provider.URL + "/v1", DisableSubagents: true}
	c, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if c != nil {
			c.Close()
		}
	}()
	item, err := c.scheduler.Create(ctx, automation.Spec{Name: "read", Workspace: dir, Prompt: "read note.txt", Kind: "interval", EverySeconds: 3600, Approval: "ask", ReuseSession: true})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err := c.scheduler.Tick(ctx, item.Next.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		item, err = c.scheduler.Get(ctx, item.Spec.ID)
		if err != nil || item.Last == nil {
			t.Fatal(item, err)
		}
	}
	if item.Failures != 1 || calls.Load() != 2 || item.Last.Outcome.Status != "skipped" || item.Last.Outcome.AttentionReason != "previous_run_waiting" || item.Last.Notification != "suppressed" {
		t.Fatalf("overlap must skip without a new run, failure or notification: %+v %+v calls=%d", item, item.Last, calls.Load())
	}
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}
	c, err = Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	history, err := c.scheduleHistory(ctx, item.Spec.ID)
	if err != nil || len(history) != 3 {
		t.Fatal(history, err)
	}
	first, second, skipped := history[2], history[1], history[0]
	if first.Outcome.SessionID == "" || first.Outcome.SessionID != second.Outcome.SessionID || first.Outcome.RunID == "" || second.Outcome.RunID == "" || first.Outcome.RunID == second.Outcome.RunID {
		t.Fatalf("expected distinct runs in the same session: %+v", history)
	}
	if len(second.PendingApprovals) != 1 || second.ExecutionVersion < 1 || len(skipped.PendingApprovals) != 0 || skipped.Outcome.RunID != "" || skipped.Outcome.SessionID != "" {
		t.Fatalf("only the second run owns the approval: %+v", history)
	}
	approve := func(id, intent string, version int64) error {
		_, err := c.scheduleOccurrenceApprove(ctx, id, intent, string(harness.AllowOnce), version)
		return err
	}
	intent, version := second.PendingApprovals[0].ID, second.ExecutionVersion
	for _, invalid := range []struct {
		id, intent string
		version    int64
	}{
		{skipped.ID, intent, version}, {first.ID, intent, version},
		{second.ID, "", version}, {second.ID, "wrong", version}, {second.ID, intent, 0}, {second.ID, intent, version + 1},
	} {
		if err := approve(invalid.id, invalid.intent, invalid.version); err == nil {
			t.Fatalf("accepted %+v", invalid)
		}
	}
	events := func(id string) string {
		t.Helper()
		var answer strings.Builder
		var after int64
		for {
			page, err := c.scheduleOccurrenceEvents(ctx, id, after, 1)
			if err != nil {
				t.Fatal(err)
			}
			p := page.(map[string]any)
			for _, e := range p["events"].([]ScheduleEventView) {
				answer.WriteString(e.Text)
			}
			if !p["has_more"].(bool) {
				return answer.String()
			}
			next := p["next_sequence"].(int64)
			if next <= after {
				t.Fatal("pagination stalled")
			}
			after = next
		}
	}
	// A pre-migration row can point at the same session but cannot inherit
	// another occurrence's logs or claim its waiting execution.
	if _, err = c.store.DB().ExecContext(ctx, `INSERT INTO harness_schedule_occurrences(id,schedule_id,due_ms,status,session_id)
VALUES('legacy',?,1,'needs_attention',?)`, item.Spec.ID, second.Outcome.SessionID); err != nil {
		t.Fatal(err)
	}
	legacy, err := c.scheduler.GetOccurrence(ctx, "legacy")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.enrichOccurrenceApprovals(ctx, []*automation.Occurrence{&legacy}); err != nil || len(legacy.PendingApprovals) != 0 || legacy.Outcome.AttentionReason != "unverified_execution" || events(legacy.ID) != "" || approve(legacy.ID, intent, version) == nil {
		t.Fatal("unverified legacy execution exposed", legacy, err)
	}
	if err := approve(second.ID, intent, version); err != nil {
		t.Fatal(err)
	}
	if err := approve(second.ID, intent, version); err == nil {
		t.Fatal("duplicate approval accepted")
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		current, err := c.scheduler.GetOccurrence(ctx, second.ID)
		if err != nil {
			t.Fatal(err)
		}
		if current.Outcome.Status != "running" || time.Now().After(deadline) {
			if current.Outcome.Status != "completed" || current.Outcome.RunID != second.Outcome.RunID || current.Outcome.Text != "second run" || calls.Load() != 3 {
				t.Fatalf("second run did not resume: %+v calls=%d", current, calls.Load())
			}
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if events(first.ID) != "first run" || events(second.ID) != "second run" || events(skipped.ID) != "" {
		t.Fatal("events leaked across occurrences")
	}
}

func TestScheduleReuseFirstRunRejectionAndSecondApproval(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Stream bool }
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Error(err)
			return
		}
		switch calls.Add(1) {
		case 1:
			skillToolResponse(w, in.Stream, "write_file", `{"path":".env.first","content":"first"}`, "", "first-request")
		case 2:
			skillToolResponse(w, in.Stream, "write_file", `{"path":".env.second","content":"second"}`, "", "second-request")
		default:
			skillToolResponse(w, in.Stream, "", "", "done")
		}
	}))
	defer provider.Close()
	c, err := Open(ctx, Config{DataDir: t.TempDir(), Provider: "openai", Model: "fixture", APIKey: "fixture", BaseURL: provider.URL + "/v1", DisableSubagents: true})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	item, err := c.scheduler.Create(ctx, automation.Spec{Name: "write", Workspace: dir, Prompt: "write the requested file", Kind: "interval", EverySeconds: 3600, Approval: "ask", ReuseSession: true})
	if err != nil {
		t.Fatal(err)
	}
	tick := func() automation.Occurrence {
		t.Helper()
		if err := c.scheduler.Tick(ctx, item.Next.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		item, err = c.scheduler.Get(ctx, item.Spec.ID)
		if err != nil || item.Last == nil {
			t.Fatal(item, err)
		}
		return *item.Last
	}
	original := tick()
	if skipped := tick(); skipped.Outcome.Status != "skipped" || skipped.Outcome.AttentionReason != "previous_run_waiting" || calls.Load() != 1 || item.Failures != 1 {
		t.Fatal("waiting first run must block new work before any completed session", skipped, item.Failures, calls.Load())
	}
	read := func() automation.Occurrence {
		t.Helper()
		deadline := time.Now().Add(15 * time.Second)
		for {
			occ, err := c.scheduler.GetOccurrence(ctx, original.ID)
			if err != nil || occ.Outcome.RunID == "" || occ.Outcome.RunID != original.Outcome.RunID {
				t.Fatal(occ, err)
			}
			if occ.Outcome.Status != "running" {
				if err := c.enrichOccurrenceApprovals(ctx, []*automation.Occurrence{&occ}); err != nil {
					t.Fatal(err)
				}
				return occ
			}
			if time.Now().After(deadline) {
				t.Fatalf("still running: %+v", occ)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	first := read()
	if len(first.PendingApprovals) != 1 {
		t.Fatal(first)
	}
	if _, err = c.scheduleOccurrenceApprove(ctx, original.ID, first.PendingApprovals[0].ID, string(harness.RejectOnce), first.ExecutionVersion); err != nil {
		t.Fatal(err)
	}
	second := read()
	if len(second.PendingApprovals) != 1 || second.PendingApprovals[0].ID == first.PendingApprovals[0].ID || second.ExecutionVersion <= first.ExecutionVersion {
		t.Fatalf("expected a separate second permission checkpoint: %+v", second)
	}
	if _, err = c.scheduleOccurrenceApprove(ctx, original.ID, first.PendingApprovals[0].ID, string(harness.AllowOnce), second.ExecutionVersion); err == nil {
		t.Fatal("accepted a previous intent at the new version")
	}
	if _, err = c.scheduleOccurrenceApprove(ctx, original.ID, second.PendingApprovals[0].ID, string(harness.AllowOnce), first.ExecutionVersion); err == nil {
		t.Fatal("accepted a new intent at the previous version")
	}
	if _, err = c.scheduleOccurrenceApprove(ctx, original.ID, second.PendingApprovals[0].ID, string(harness.AllowOnce), second.ExecutionVersion); err != nil {
		t.Fatal(err)
	}
	if final := read(); final.Outcome.Status != "completed" || final.Outcome.Text != "done" || len(final.PendingApprovals) != 0 {
		t.Fatal(final)
	}
	if _, err := os.Stat(filepath.Join(dir, ".env.first")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("rejected write executed", err)
	}
	if body, err := os.ReadFile(filepath.Join(dir, ".env.second")); err != nil || string(body) != "second" {
		t.Fatal("approved write missing", string(body), err)
	}
}

func TestScheduleInlineApproveResumesExecutionAndUpdatesBotEvent(t *testing.T) {
	ctx := t.Context()
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Stream bool `json:"stream"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		if calls.Add(1) == 1 {
			skillToolResponse(w, req.Stream, "write_file", `{"path":".env.test","content":"approved-ok"}`, "")
		} else {
			skillToolResponse(w, req.Stream, "", "", "inline approval succeeded")
		}
	}))
	defer provider.Close()

	c, err := Open(ctx, Config{DataDir: t.TempDir(), Provider: "openai", Model: "fixture", APIKey: "fixture", BaseURL: provider.URL + "/v1", DisableSubagents: true})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	dir := t.TempDir()
	topic, err := c.service.NewPersonalTopic(ctx, dir, harness.ApprovalAuto, 0)
	if err != nil {
		t.Fatal(err)
	}
	item, err := c.scheduler.Create(ctx, automation.Spec{
		Name:      "Write env",
		Workspace: dir,
		Prompt:    "Write .env.test",
		Kind:      "once",
		At:        time.Now().Add(time.Hour),
		Notify: &automation.NotificationTarget{
			Channel:      "desktop",
			Account:      "local",
			Conversation: "bot_current",
			Sender:       "desktop",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = c.scheduler.Tick(ctx, time.Now().Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}

	call := func(input map[string]any) (any, error) {
		raw, _ := json.Marshal(input)
		var fields map[string]json.RawMessage
		_ = json.Unmarshal(raw, &fields)
		return c.ManageLocal(ctx, localhost.ManagementRequest{Operation: input["operation"].(string), Fields: fields})
	}
	inboxResp, err := call(map[string]any{"operation": "schedule.inbox", "limit": 20})
	if err != nil {
		t.Fatal(err)
	}
	rawInbox, _ := json.Marshal(inboxResp)
	var inbox struct {
		Items []automation.Occurrence `json:"items"`
	}
	if err = json.Unmarshal(rawInbox, &inbox); err != nil || len(inbox.Items) != 1 {
		t.Fatalf("unexpected inbox: %s %v", rawInbox, err)
	}
	occ := inbox.Items[0]
	if occ.ScheduleID != item.Spec.ID || occ.Outcome.Status != "needs_attention" || len(occ.PendingApprovals) != 1 || occ.PendingApprovals[0].ToolName != "write_file" || occ.ExecutionVersion <= 0 {
		t.Fatalf("expected enriched pending approval on needs_attention occurrence: %+v", occ)
	}

	// Approve inline via schedule.occurrence.approve!
	if _, err = call(map[string]any{
		"operation":        "schedule.occurrence.approve",
		"id":               occ.ID,
		"intent_id":        occ.PendingApprovals[0].ID,
		"decision":         "allow_once",
		"expected_version": occ.ExecutionVersion,
	}); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(15 * time.Second)
	var after automation.Occurrence
	for time.Now().Before(deadline) {
		after, err = c.scheduler.GetOccurrence(ctx, occ.ID)
		if err == nil && after.Outcome.Status == "completed" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if after.Outcome.Status != "completed" || !strings.Contains(after.Outcome.Text, "inline approval succeeded") {
		t.Fatalf("expected inline approval to complete occurrence, got: %+v", after)
	}
	content, err := os.ReadFile(filepath.Join(dir, ".env.test"))
	if err != nil || string(content) != "approved-ok" {
		t.Fatalf("expected approved write_file output, got %q (%v)", string(content), err)
	}
	// Bot's schedule_result event should be updated in-place to completed!
	events, err := c.service.Store.History(ctx, topic.MainSessionID)
	if err != nil {
		t.Fatal(err)
	}
	var schedEv *harness.RunEvent
	for i := range events {
		if events[i].Kind == "schedule_result" && events[i].Schedule != nil && events[i].Schedule.OccurrenceID == occ.ID {
			schedEv = &events[i]
		}
	}
	if schedEv == nil || schedEv.Schedule.Status != "completed" {
		t.Fatalf("expected updated completed schedule_result event in Bot session, got: %+v", schedEv)
	}
}
