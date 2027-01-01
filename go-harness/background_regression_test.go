package deerflow

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/testutil"
)

func TestSDKBackgroundAgentStreamingAndLaterTurnInspection(t *testing.T) {
	runTaskInspection(t, "")
}

func TestBuiltinEngineTaskInspection(t *testing.T) {
	runTaskInspection(t, EngineADK)
}

func runTaskInspection(t *testing.T, engine string) {
	for _, scenario := range []string{"task_status", "task_status_failed", "task_cancel", "task_wait", "task_status_missing", "handoff", "detached_topic"} {
		t.Run(scenario, func(t *testing.T) {
			detached := scenario == "detached_topic"
			gate := make(chan struct{})
			release := sync.OnceFunc(func() { close(gate) })
			var childCalls atomic.Int32
			var target atomic.Value
			target.Store("")
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Stream   bool
					Messages []struct {
						Role, Content string
					}
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					http.Error(w, "bad fixture", http.StatusBadRequest)
					return
				}
				lastUser, toolResult := "", ""
				for _, m := range req.Messages {
					if m.Role == "user" {
						lastUser, toolResult = m.Content, ""
					} else if m.Role == "tool" {
						toolResult = m.Content
					}
				}
				if strings.Contains(lastUser, "STREAM_CHILD") {
					childCalls.Add(1)
					if detached {
						for _, m := range req.Messages {
							if strings.Contains(m.Content, "PARENT_ONLY") {
								t.Error("unrelated parent input reached child")
							}
						}
						select {
						case <-gate:
						case <-r.Context().Done():
							return
						}
					}
					if scenario == "handoff" && !strings.Contains(lastUser, "only inspect") {
						t.Error("missing delegated constraint")
					}
					if scenario == "task_status_failed" {
						http.Error(w, `{"error":{"message":"fixture model request rejected"}}`, http.StatusBadRequest)
						return
					}
					// Require a streaming child on the same turn that we inspect below.
					if scenario == "task_status" && !req.Stream {
						t.Error("background child made a non-stream request")
						http.Error(w, `{"error":{"message":"Non-stream chat request is currently not supported"}}`, http.StatusBadRequest)
						return
					}
					skillToolResponse(w, req.Stream, "", "", "BG-CHILD-OK")
					return
				}
				if lastUser == "PARENT_ONLY follow-up" {
					skillToolResponse(w, req.Stream, "", "", "second question answered")
					return
				}
				if toolResult != "" {
					if lastUser == "INSPECT_PREVIOUS_TURN" {
						want := `"status":"completed"`
						if scenario == "handoff" {
							want = `"status":"partial"`
						}
						if scenario == "task_wait" {
							want = "permission denied"
						} else if scenario == "task_status_failed" {
							want = `"status":"failed"`
						} else if scenario == "task_status_missing" {
							want = "not found"
						}
						if !strings.Contains(toolResult, want) {
							t.Errorf("inspection result=%s want %s", toolResult, want)
						}
					}
					skillToolResponse(w, req.Stream, "", "", "parent finished")
					return
				}
				if lastUser == "INSPECT_PREVIOUS_TURN" {
					name := scenario
					id := target.Load().(string)
					if scenario == "task_status_missing" {
						name, id = "task_status", "missing-task"
					} else if scenario == "task_status_failed" || scenario == "handoff" || detached {
						name = "task_status"
					}
					args := fmt.Sprintf(`{"taskId":%q}`, id)
					if name == "task_wait" {
						args = fmt.Sprintf(`{"taskId":%q,"afterVersion":1}`, id)
					}
					skillToolResponse(w, req.Stream, name, args, "")
					return
				}
				args := `{"instruction":"STREAM_CHILD: reply BG-CHILD-OK without tools"}`
				if scenario == "handoff" {
					args = `{"instruction":"STREAM_CHILD: reply BG-CHILD-OK without tools","handoff":{"goal":"read","constraints":["only inspect"]}}`
				}
				skillToolResponse(w, req.Stream, "background_agent", args, "")
			}))
			defer provider.Close()
			ctx, cancel := context.WithTimeout(context.Background(), testutil.IntegrationTimeout(30*time.Second))
			defer cancel()
			c, err := Open(ctx, Config{NewSessionEngine: engine, DataDir: t.TempDir(), Provider: "openai", Model: "fixture", APIKey: "fixture", BaseURL: provider.URL + "/v1", BackgroundWorkers: 1, PermissionMode: harness.PermissionModeFullAccess})
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			defer release()
			var session harness.Session
			start := "START_CHILD"
			if detached {
				session = newAttachedBotTopic(t, ctx, c, t.TempDir(), 0)
				start += " PARENT_ONLY"
			} else {
				session, err = c.NewSession(ctx, t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
			}
			first, err := c.Run(ctx, session.ID, []harness.Content{{Type: "text", Text: start}}, nil, nil)
			if err != nil || first.Execution == nil || first.Execution.Status != harness.ExecutionCompleted {
				t.Fatalf("first=%+v err=%v", first, err)
			}
			tasks, err := c.BackgroundTasks(ctx, session.ID, "", 10)
			if err != nil || len(tasks) != 1 {
				t.Fatalf("tasks=%+v err=%v", tasks, err)
			}
			task := tasks[0]
			if detached {
				// Do not unblock the provider until a second root turn has
				// completed in the parent. task_wait cannot pass this gate.
				interruption, err := c.Run(ctx, session.ID, []harness.Content{{Type: "text", Text: "PARENT_ONLY follow-up"}}, nil, nil)
				if err != nil || interruption.Execution == nil || interruption.Execution.Status != harness.ExecutionCompleted || interruption.Execution.RunID == first.Execution.RunID {
					t.Fatalf("foreground still occupied: %+v %v", interruption, err)
				}
				other := newAttachedBotTopic(t, ctx, c, session.CWD, 1)
				if otherTasks, err := c.BackgroundTasks(ctx, other.ID, "", 10); err != nil || len(otherTasks) != 0 {
					t.Fatalf("new topic inherited old tasks: %v %v", otherTasks, err)
				}
				release()
			}
			for task.Status == "pending" || task.Status == "running" {
				task, err = c.WaitBackgroundTask(ctx, session.ID, task.ID, task.Version)
				if err != nil {
					t.Fatal(err)
				}
			}
			wantStatus := "completed"
			if scenario == "task_status_failed" {
				wantStatus = "failed"
			}
			if task.Status != wantStatus || childCalls.Load() != 1 || wantStatus == "completed" && !strings.Contains(string(task.Result), "BG-CHILD-OK") {
				t.Fatalf("child calls=%d task=%+v", childCalls.Load(), task)
			}
			if scenario == "handoff" {
				var report harness.DelegationReport
				if json.Unmarshal(task.Result, &report) != nil || report.Status != "partial" || report.Summary != "BG-CHILD-OK" {
					t.Fatalf("child report=%s", task.Result)
				}
			}
			target.Store(task.ID)
			if detached {
				if _, err = c.service.Store.ResumePersonalTopic(ctx, session.ID, 2); err != nil {
					t.Fatal(err)
				}
			}
			second, err := c.Run(ctx, session.ID, []harness.Content{{Type: "text", Text: "INSPECT_PREVIOUS_TURN"}}, nil, nil)
			if err != nil || second.Execution == nil || second.Execution.Status != harness.ExecutionCompleted || second.Execution.RunID == first.Execution.RunID {
				t.Fatalf("later inspection=%+v err=%v", second, err)
			}
			receipts, err := c.ListToolReceipts(ctx, session.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, receipt := range receipts {
				if receipt.State == harness.ReceiptUncertain || receipt.State == harness.ReceiptStarted {
					t.Fatalf("inspection blocked session: %+v", receipt)
				}
			}
			var deliveries int
			if err = c.store.DB().QueryRowContext(ctx, `SELECT count(*) FROM harness_task_deliveries WHERE run_id=?`, second.Execution.RunID).Scan(&deliveries); err != nil || deliveries != 0 {
				t.Fatalf("later turn consumed prior root delivery: %d %v", deliveries, err)
			}
			if childCalls.Load() != 1 {
				t.Fatal("inspection replayed child execution")
			}
		})
	}
}

func TestPersonalHomeChildReuse(t *testing.T) {
	runHomeChildReuse(t, "")
}

func TestBuiltinEngineHomeChildReuse(t *testing.T) {
	runHomeChildReuse(t, EngineADK)
}

func runHomeChildReuse(t *testing.T, engine string) {
	var child atomic.Value
	child.Store("")
	var calls atomic.Int32
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Stream   bool
			Messages []struct{ Role, Content string }
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			http.Error(w, "fixture", 400)
			return
		}
		last, tool, history := "", "", false
		for _, m := range req.Messages {
			if m.Role == "user" {
				last, tool = m.Content, ""
			}
			if m.Role == "tool" {
				tool = m.Content
			}
			if m.Role == "assistant" && strings.Contains(m.Content, "private-child-marker-458") {
				history = true
			}
		}
		if strings.HasPrefix(last, "child-step-") {
			calls.Add(1)
			if !strings.Contains(last, "child-step-next") {
				skillToolResponse(w, req.Stream, "", "", "private-child-marker-458")
			} else {
				if !history {
					t.Error("second execution did not see the previous child reply")
				}
				select {
				case <-gate:
				case <-r.Context().Done():
					return
				}
				skillToolResponse(w, req.Stream, "", "", "continued")
			}
			return
		}
		if tool != "" {
			if last != "start" && last != "next" && strings.Contains(tool, "effects are unconfirmed") {
				t.Error("an admission rejection must not report an uncertain execution")
			}
			skillToolResponse(w, req.Stream, "", "", "checked")
			return
		}
		id := child.Load().(string)
		role := "worker"
		if last == "unknown" {
			id = "unknown-child"
		}
		if last == "wrong-role" {
			role = "other"
		}
		fields := map[string]string{"instruction": "child-step-" + last, "role": role}
		if id != "" {
			fields["childSessionId"] = id
		}
		args, _ := json.Marshal(fields)
		skillToolResponse(w, req.Stream, "background_agent", string(args), "", "dispatch-"+last)
	}))
	defer provider.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	auto := false
	c, err := Open(ctx, Config{NewSessionEngine: engine, DataDir: t.TempDir(), Provider: "openai", Model: "fixture", APIKey: "fixture", BaseURL: provider.URL + "/v1", BackgroundWorkers: 2, PermissionMode: harness.PermissionModeAsk,
		Subagents: &harness.SubagentsConfig{AutoContinue: &auto, CustomAgents: map[string]harness.AgentConfig{
			"worker": {Description: "work", SystemPrompt: "Complete child work"},
			"other":  {Description: "review", SystemPrompt: "Review child work"},
		}}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	defer release()
	s := newAttachedBotTopic(t, ctx, c, t.TempDir(), 0)
	run := func(session, action string, count int) []harness.BackgroundTask {
		t.Helper()
		_, err := c.Run(ctx, session, []harness.Content{{Type: "text", Text: action}}, nil, func(_ context.Context, _ harness.PermissionRequest) (harness.PermissionDecision, error) {
			return harness.AllowOnce, nil
		})
		if err != nil {
			t.Fatalf("%s: %v", action, err)
		}
		tasks, err := c.BackgroundTasks(ctx, session, "", 10)
		if err != nil || len(tasks) != count {
			t.Fatalf("%s: %d tasks, want %d: %v", action, len(tasks), count, err)
		}
		return tasks
	}
	wait := func(task harness.BackgroundTask) {
		t.Helper()
		for task.Status == "pending" || task.Status == "running" {
			task, err = c.WaitBackgroundTask(ctx, s.ID, task.ID, task.Version)
			if err != nil {
				t.Fatal(err)
			}
		}
		if task.Status != "completed" {
			t.Fatalf("%s %s", task.Status, task.Error)
		}
	}
	first := run(s.ID, "start", 1)[0]
	wait(first)
	child.Store(first.ChildSessionID)
	run(s.ID, "unknown", 1)
	run(s.ID, "wrong-role", 1)
	other, err := c.NewSession(ctx, s.CWD)
	if err != nil {
		t.Fatal(err)
	}
	run(other.ID, "foreign", 0)
	tasks := run(s.ID, "next", 2)
	next := tasks[0]
	if next.ID == first.ID {
		next = tasks[1]
	}
	if next.ID == first.ID || next.ChildSessionID != first.ChildSessionID || next.ChildSessionID == "" {
		t.Fatal("wrong follow-up identity")
	}
	run(s.ID, "busy", 2)
	// The read side must not invoke the model, attach to the child, expose
	// its transcript, or conflate distinct runs using the same child.
	view, err := c.service.Store.PersonalToday(ctx, 1, "UTC", time.Now())
	if err != nil || view.Partial || len(view.Items) != 2 || view.Items[0].Group != "active" || view.Items[0].Run != next.ID || view.Items[1].Run != first.ID {
		t.Fatalf("today while running: %+v %v", view, err)
	}
	raw, _ := json.Marshal(view)
	if strings.Contains(string(raw), "private-child-marker-458") || strings.Contains(string(raw), first.ChildSessionID) {
		t.Fatal("leaked child transcript or ID")
	}
	release()
	wait(next)
	var roots, receipts int
	if err = c.store.DB().QueryRow("SELECT count(DISTINCT root_id) FROM budget_members WHERE id IN (?,?)", first.ID, next.ID).Scan(&roots); err != nil || roots != 2 {
		t.Fatal("distinct root budgets", roots, err)
	}
	if err = c.store.DB().QueryRow("SELECT count(*) FROM harness_tool_receipts WHERE session_id=? AND tool_call_id IN ('dispatch-start','dispatch-next')", s.ID).Scan(&receipts); err != nil || receipts != 2 || calls.Load() != 2 {
		t.Fatal("distinct dispatch receipts", receipts, err, calls.Load())
	}
}
