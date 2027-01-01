package deerflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/background"
	"github.com/omengye/deerflow-acp/go-harness/internal/testutil"
)

func TestSDKNativeBackgroundChildApprovalAcrossRestart(t *testing.T) {
	runChildApprovalAcrossRestart(t, "")
}

func TestBuiltinEngineBackgroundApproval(t *testing.T) {
	runChildApprovalAcrossRestart(t, EngineADK)
}

func runChildApprovalAcrossRestart(t *testing.T, engine string) {
	for _, decision := range []harness.PermissionDecision{harness.AllowOnce, harness.RejectOnce, harness.PermissionCancelled, "inherited_allow_always"} {
		t.Run(string(decision), func(t *testing.T) {
			var parentCalls, childCalls atomic.Int32
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Model string `json:"model"`
					Tools []struct {
						Function struct{ Name string } `json:"function"`
					} `json:"tools"`
					Stream   bool `json:"stream"`
					Messages []struct {
						Role    string          `json:"role"`
						Content json.RawMessage `json:"content"`
					} `json:"messages"`
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
					http.Error(w, "bad fixture request", 400)
					return
				}
				isChild, hasTool := false, false
				for _, m := range request.Messages {
					if m.Role == "user" && strings.Contains(string(m.Content), "CHILD_INSTRUCTION") {
						isChild = true
					}
					if m.Role == "tool" {
						hasTool = true
					}
				}
				if isChild {
					childCalls.Add(1)
					for _, msg := range request.Messages {
						if msg.Role == "system" && strings.Contains(string(msg.Content), "NEW_ROLE_VERSION") {
							t.Error("background restart used new role instructions")
						}
					}
					if request.Model != "child-wire" || r.Header.Get("Authorization") != "Bearer child-fixture" {
						t.Error("child did not use its role's model route")
					}
					for _, item := range request.Tools {
						if item.Function.Name != "write_file" {
							t.Errorf("role exposed extra tool: %s", item.Function.Name)
						}
					}
				} else {
					parentCalls.Add(1)
				}
				if !request.Stream {
					message := map[string]any{"role": "assistant", "content": "Work finished"}
					finish := "stop"
					if !hasTool {
						name, id, args := "background_agent", "delegate-once", `{ "instruction": "CHILD_INSTRUCTION: write child.txt", "description": "child work" }`
						if isChild {
							name, id, args = "write_file", "child-write-once", `{ "path": "child.txt", "content": "durable child" }`
						}
						message["content"] = nil
						message["tool_calls"] = []any{map[string]any{"id": id, "type": "function", "function": map[string]any{"name": name, "arguments": args}}}
						finish = "tool_calls"
					}
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{"id": "fixture", "object": "chat.completion", "choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": finish}}, "usage": map[string]int{"prompt_tokens": 50, "completion_tokens": 30, "total_tokens": 80}})
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				if !hasTool {
					name, id, args := "background_agent", "delegate-once", `{ "instruction": "CHILD_INSTRUCTION: write child.txt", "description": "child work" }`
					if isChild {
						name, id, args = "write_file", "child-write-once", `{ "path": "child.txt", "content": "durable child" }`
					}
					raw, _ := json.Marshal(args)
					fmt.Fprintf(w, "data: {\"id\":\"fixture\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":%q,\"type\":\"function\",\"function\":{\"name\":%q,\"arguments\":%s}}]},\"finish_reason\":\"tool_calls\"}]}\n\n", id, name, raw)
				} else {
					fmt.Fprint(w, "data: {\"id\":\"fixture\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Work finished\"},\"finish_reason\":\"stop\"}]}\n\n")
				}
				fmt.Fprint(w, "data: {\"id\":\"fixture\",\"choices\":[],\"usage\":{\"prompt_tokens\":50,\"completion_tokens\":30,\"total_tokens\":80}}\n\ndata: [DONE]\n\n")
			}))
			defer provider.Close()
			ctx, cancel := context.WithTimeout(context.Background(), testutil.IntegrationTimeout(30*time.Second))
			defer cancel()
			limits := harness.BudgetLimits{MaxModelCalls: 8, MaxToolCalls: 2, MaxTokens: 100000}
			cfg := Config{DataDir: t.TempDir(), Provider: "openai", Model: "fixture", APIKey: "fixture", BaseURL: provider.URL + "/v1", BackgroundWorkers: 1, PermissionRules: harness.PermissionRuleSet{{Action: harness.PermissionActionAsk, Tool: "background_agent"}, {Action: harness.PermissionActionAsk, Tool: "write_file"}}, Budget: &limits,
				ModelOutputLimits: fixtureModelOutputLimits(256, "fixture")}
			one := 1
			cfg.NewSessionEngine = engine
			cfg.Subagents = &harness.SubagentsConfig{MaxConcurrent: &one, MaxTasksPerRoot: &one, Agents: map[string]harness.AgentConfig{"general-purpose": {Model: "child-route", Tools: []string{"write_file"}}}}
			cfg.ModelRoutes = map[string]harness.ModelRoute{"child-route": {Provider: "openai", Model: "child-wire", BaseURL: provider.URL + "/v1", APIKey: "child-fixture"}}
			cfg.ModelOutputLimits["child-route"] = cfg.ModelOutputLimits["fixture"]
			c, err := Open(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if c != nil {
					if err := c.Close(); err != nil {
						t.Error(err)
					}
				}
			}()
			workspace := t.TempDir()
			sess, err := c.NewSession(ctx, workspace)
			if err != nil {
				t.Fatal(err)
			}
			if decision == "inherited_allow_always" {
				if _, err = c.SetConfigOption(ctx, sess.ID, "approval", harness.ApprovalFullAccess); err != nil {
					t.Fatal(err)
				}
			}
			result, err := c.Run(ctx, sess.ID, []harness.Content{{Type: "text", Text: "Delegate the child work"}}, nil, func(_ context.Context, p harness.PermissionRequest) (harness.PermissionDecision, error) {
				if decision == "inherited_allow_always" {
					t.Error("inherited policy unnecessarily requested human permission")
				}
				if p.ToolName != "background_agent" {
					t.Errorf("parent approved child effect: %s", p.ToolName)
				}
				return harness.AllowOnce, nil
			})
			if err != nil || result.Execution == nil || result.Execution.Status != harness.ExecutionCompleted {
				t.Fatalf("parent result=%+v err=%v", result, err)
			}
			tasks, err := c.BackgroundTasks(ctx, sess.ID, "", 10)
			if err != nil || len(tasks) != 1 {
				t.Fatalf("tasks=%+v err=%v", tasks, err)
			}
			task := tasks[0]
			var bindingData []byte
			var binding background.Binding
			if err = c.store.DB().QueryRowContext(ctx, `SELECT payload FROM harness_background_bindings WHERE task_id=?`, task.ID).Scan(&bindingData); err != nil {
				t.Fatal(err)
			}
			if err = json.Unmarshal(bindingData, &binding); err != nil {
				t.Fatal(err)
			}
			if err = c.background.Validate(ctx, binding); err != nil {
				t.Fatalf("saved role cannot be reconstructed: %v", err)
			}
			for task.Status == "pending" || task.Status == "running" {
				task, err = c.WaitBackgroundTask(ctx, sess.ID, task.ID, task.Version)
				if err != nil {
					t.Fatal(err)
				}
			}
			if decision == "inherited_allow_always" {
				if task.Status != "completed" || task.Interaction != nil || task.Attempt != 1 || task.BlockedReason != "" {
					t.Fatalf("policy did not complete child in one attempt: %+v", task)
				}
				data, readErr := os.ReadFile(filepath.Join(workspace, "child.txt"))
				if readErr != nil || string(data) != "durable child" {
					t.Fatalf("inherited policy effect=%q err=%v", data, readErr)
				}
				budget, snapshotErr := c.budgets.Snapshot(ctx, result.Execution.RunID)
				if snapshotErr != nil || budget.ToolCalls != 2 || budget.ModelCalls != 4 || budget.HeldTokens != 0 || budget.BlockedReason != "" {
					t.Fatalf("inherited policy shared budget=%+v err=%v", budget, snapshotErr)
				}
				deadline := time.Now().Add(5 * time.Second)
				for {
					var pending int
					if err := c.store.DB().QueryRowContext(ctx, `SELECT count(*) FROM eino_task_notifications WHERE task_id=?`, task.ID).Scan(&pending); err != nil {
						t.Fatal(err)
					}
					if pending == 0 {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("background notification delivery did not settle")
					}
					time.Sleep(20 * time.Millisecond)
				}
				notifications, err := c.BackgroundNotifications(ctx, sess.ID, 0, 100)
				if err != nil || len(notifications) == 0 {
					t.Fatalf("background notifications=%+v err=%v", notifications, err)
				}
				for _, notification := range notifications {
					if err := c.AcknowledgeBackgroundNotification(ctx, sess.ID, notification.ID); err != nil {
						t.Fatal(err)
					}
				}
				if err := c.CloseSession(ctx, sess.ID); err != nil {
					t.Fatal(err)
				}
				if already, err := c.service.DeleteSession(ctx, sess.ID); err != nil || already {
					t.Fatalf("completed task graph delete: already=%v err=%v", already, err)
				}
				for _, id := range []string{sess.ID, task.ChildSessionID} {
					if _, err := c.service.Store.Session(ctx, id); !errors.Is(err, harness.ErrNotFound) {
						t.Fatalf("deleted graph session %s remains: %v", id, err)
					}
				}
				if _, err := os.Stat(filepath.Join(workspace, "child.txt")); err != nil {
					t.Fatalf("workspace file removed with graph: %v", err)
				}
				var invocations int
				if err := c.store.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM harness_agent_invocations`).Scan(&invocations); err != nil || invocations != 0 {
					t.Fatalf("deleted session retained role records: %d %v", invocations, err)
				}
				return
			}
			if task.Status != "waiting_input" || task.Interaction == nil || !task.Interaction.Resumable || len(task.Interaction.WaitingInputs) != 1 {
				t.Fatalf("child did not durably pause: %+v", task)
			}
			preview, previewErr := c.BackgroundPermission(ctx, sess.ID, harness.BackgroundPermissionQuery{TaskID: task.ID, InteractionID: task.Interaction.ID, TaskVersion: task.Version, IntentID: task.Interaction.WaitingInputs[0].ID})
			// The broker binds the exact validated provider bytes, including
			// key order and whitespace, for both initial and reopened previews.
			const expectedArguments = `{ "path": "child.txt", "content": "durable child" }`
			if previewErr != nil || preview.ToolName != "write_file" || string(preview.Arguments) != expectedArguments {
				t.Fatalf("saved child approval preview=%+v err=%v", preview, previewErr)
			}
			if _, err := os.Stat(filepath.Join(workspace, "child.txt")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("child executed before approval: %v", err)
			}
			if parentCalls.Load() != 2 || childCalls.Load() != 1 {
				t.Fatalf("provider calls parent=%d child=%d", parentCalls.Load(), childCalls.Load())
			}
			if _, err := c.LoadSession(ctx, task.ChildSessionID, workspace, false, nil); err == nil {
				t.Fatal("foreground attached to task child")
			}
			listed, err := c.service.Store.List(ctx, "", "", 100)
			if err != nil || len(listed) != 1 || listed[0].ID != sess.ID {
				t.Fatalf("child leaked through normal list: %+v %v", listed, err)
			}
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
			c = nil
			role := cfg.Subagents.Agents["general-purpose"]
			role.SystemPrompt = "NEW_ROLE_VERSION"
			cfg.Subagents.Agents["general-purpose"] = role
			c, err = Open(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = c.LoadSession(ctx, sess.ID, workspace, false, nil); err != nil {
				t.Fatal(err)
			}
			reopened, err := c.BackgroundTask(ctx, sess.ID, task.ID)
			if err != nil || reopened.Interaction == nil || !reopened.Interaction.Resumable || reopened.Version != task.Version || reopened.Interaction.ID != task.Interaction.ID {
				t.Fatalf("reopened=%+v err=%v", reopened, err)
			}
			if childCalls.Load() != 1 {
				t.Fatal("startup replayed waiting task")
			}
			preview, previewErr = c.BackgroundPermission(ctx, sess.ID, harness.BackgroundPermissionQuery{TaskID: reopened.ID, InteractionID: reopened.Interaction.ID, TaskVersion: reopened.Version, IntentID: task.Interaction.WaitingInputs[0].ID})
			if previewErr != nil || preview.ToolName != "write_file" || string(preview.Arguments) != expectedArguments {
				t.Fatalf("reopened child approval preview=%+v err=%v", preview, previewErr)
			}
			approval := harness.TaskApproval{ID: reopened.Interaction.ID, TaskVersion: reopened.Version, Decision: decision}
			if decision == harness.PermissionCancelled {
				task, err = c.CancelBackgroundTask(ctx, sess.ID, task.ID)
			} else {
				task, err = c.ApproveBackgroundTask(ctx, sess.ID, task.ID, approval)
			}
			if err != nil {
				t.Fatal(err)
			}
			for task.Status == "pending" || task.Status == "running" {
				task, err = c.WaitBackgroundTask(ctx, sess.ID, task.ID, task.Version)
				if err != nil {
					t.Fatal(err)
				}
			}
			wantStatus := "completed"
			if decision == harness.PermissionCancelled {
				wantStatus = "canceled"
			}
			if task.Status != wantStatus || task.BlockedReason != "" {
				t.Fatalf("finished child=%+v", task)
			}
			data, err := os.ReadFile(filepath.Join(workspace, "child.txt"))
			if decision == harness.AllowOnce {
				if err != nil || string(data) != "durable child" {
					t.Fatalf("child file=%q err=%v", data, err)
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unapproved child effect=%q err=%v", data, err)
			}
			budget, err := c.budgets.Snapshot(ctx, result.Execution.RunID)
			if err != nil || budget.ToolCalls != 2 || budget.ModelCalls != int(parentCalls.Load()+childCalls.Load()) || budget.HeldTokens != 0 || budget.BlockedReason != "" {
				t.Fatalf("shared budget=%+v err=%v", budget, err)
			}
			if decision != harness.PermissionCancelled && childCalls.Load() != 2 {
				t.Fatalf("child repeated model=%d", childCalls.Load())
			}
			var count int
			if err := c.store.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM harness_agent_invocations WHERE root_id=?`, result.Execution.RunID).Scan(&count); err != nil || count != 1 {
				t.Fatalf("background restart reset task identity: count=%d err=%v", count, err)
			}
			if _, err := c.ApproveBackgroundTask(ctx, sess.ID, task.ID, approval); err == nil {
				t.Fatal("stale task approval executed twice")
			}
		})
	}
}
