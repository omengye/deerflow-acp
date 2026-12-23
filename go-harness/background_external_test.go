package deerflow

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/background"
)

func TestExternalPermissionSurvivesHeartbeat(t *testing.T) {
	p := externalPermission{version: 6, scope: background.TaskScope{Attempt: 2}}
	task := harness.BackgroundTask{Status: "running", Attempt: 2, Version: 9}
	if !p.acceptsVersion(6, task) || !p.acceptsVersion(9, task) || p.acceptsVersion(5, task) || p.acceptsVersion(10, task) {
		t.Fatal("invalid approval version range for a live request")
	}
	task.Attempt++
	if p.acceptsVersion(6, task) {
		t.Fatal("a replacement process inherited an approval")
	}
}

// Run the production background host, task tree, tool middleware and ACP
// subprocess. The parent model fixture dispatches the precise test instruction.
func TestExternalACPBackground(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	agent := harness.ACPAgentConfig{Command: exe, Args: []string{"-test.run=^TestBackgroundACPProcess$"}, Env: map[string]string{"ACPTASK_FIXTURE": "yes"}, WorkspaceMode: "session"}
	t.Run("parallel_and_followup", func(t *testing.T) { externalTaskTurns(t, agent, false, false) })
	t.Run("permissions", func(t *testing.T) { externalTaskTurns(t, agent, false, true) })
}

func TestExternalACPBackgroundAgyLive(t *testing.T) {
	if os.Getenv("DEERFLOW_TEST_AGY_BACKGROUND") != "1" {
		t.Skip("set DEERFLOW_TEST_AGY_BACKGROUND=1 to run the local signed-in agy")
	}
	exe, err := exec.LookPath("agy")
	if err != nil {
		t.Fatal(err)
	}
	externalTaskTurns(t, harness.ACPAgentConfig{Command: exe, Args: []string{"acp", "--disable-telemetry"}, WorkspaceMode: "session", TimeoutSeconds: 120}, true, false)
}

func externalTaskTurns(t *testing.T, agent harness.ACPAgentConfig, live, permissions bool) {
	var turn atomic.Value
	type modelCall struct{ name, args string }
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Stream   bool
			Messages []struct {
				Role    string
				Content json.RawMessage
			}
			Tools []struct {
				Function struct {
					Name       string
					Parameters struct{ Properties map[string]json.RawMessage }
				}
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		m := map[string]any{"role": "assistant", "content": "submitted"}
		finish := "stop"
		dispatch := false
		for _, message := range req.Messages {
			if message.Role == "user" && strings.Contains(string(message.Content), "Delegate the next fixture instruction") {
				dispatch = true
			}
			if message.Role == "tool" {
				dispatch = false
			}
		}
		if dispatch {
			var ok bool
			for _, tool := range req.Tools {
				if tool.Function.Name == "background_agent" {
					ok = tool.Function.Parameters.Properties["externalAgent"] != nil && tool.Function.Parameters.Properties["instruction"] != nil
				}
			}
			if !ok {
				t.Error("background_agent omitted external parameters")
			}
			m["content"] = nil
			call := turn.Load().(modelCall)
			m["tool_calls"] = []any{map[string]any{"index": 0, "type": "function", "id": "submit-" + rand.Text(), "function": map[string]string{"name": call.name, "arguments": call.args}}}
			finish = "tool_calls"
		}
		writeTreeModelResponse(w, req.Stream, m, finish)
	}))
	defer provider.Close()
	timeout := 2 * time.Minute
	if live {
		timeout = 4 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cfg := Config{DataDir: t.TempDir(), Provider: "openai", Model: "parent", BaseURL: provider.URL + "/v1", APIKey: "local-fixture", ACPAgents: map[string]harness.ACPAgentConfig{"agy": agent}, PermissionMode: harness.PermissionModeFullAccess, Subagents: &harness.SubagentsConfig{}, BackgroundWorkers: 2}
	if permissions {
		cfg.PermissionMode = harness.PermissionModeAuto
	}
	c, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	cwd := t.TempDir()
	marker := "external-" + rand.Text()
	if err := os.WriteFile(filepath.Join(cwd, "marker.txt"), []byte(marker), 0600); err != nil {
		t.Fatal(err)
	}
	session, err := c.NewSession(ctx, cwd)
	if err != nil {
		t.Fatal(err)
	}
	known := map[string]bool{}
	issue := func(prompt, prior string) harness.BackgroundTask {
		t.Helper()
		in := map[string]string{"externalAgent": "agy", "instruction": prompt}
		if prior != "" {
			in["followupTaskId"] = prior
		}
		args, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		turn.Store(modelCall{"background_agent", string(args)})
		t.Logf("dispatching %s", prompt)
		var observed []harness.RunEvent
		result, err := c.Run(ctx, session.ID, []harness.Content{{Type: "text", Text: "Delegate the next fixture instruction."}}, func(_ context.Context, e harness.RunEvent) error {
			if e.Kind == "tool_end" || e.Kind == "tool_update" {
				observed = append(observed, e)
			}
			return nil
		}, func(_ context.Context, p harness.PermissionRequest) (harness.PermissionDecision, error) {
			if p.ToolName != "background_agent" {
				t.Errorf("unexpected parent permission %s", p.ToolName)
			}
			return harness.AllowOnce, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		tasks, err := c.BackgroundTasks(ctx, session.ID, "", 100)
		if err != nil {
			t.Fatal(err)
		}
		for _, task := range tasks {
			if !known[task.ID] {
				known[task.ID] = true
				t.Logf("accepted %s (%s)", task.ID, task.Status)
				return task
			}
		}
		t.Fatalf("missing submitted task; prior count %d; result %+v; tool outcomes %+v", len(known), result, observed)
		return harness.BackgroundTask{}
	}
	queryStatus := func(id string) harness.BackgroundTask {
		t.Helper()
		args, _ := json.Marshal(map[string]string{"taskId": id})
		turn.Store(modelCall{"task_status", string(args)})
		var payload string
		_, err := c.Run(ctx, session.ID, []harness.Content{{Type: "text", Text: "Delegate the next fixture instruction (query status)."}}, func(_ context.Context, e harness.RunEvent) error {
			if e.ToolName == "task_status" && e.Kind == "tool_end" && len(e.Content) > 0 {
				payload = e.Content[0].Text
			}
			return nil
		}, func(_ context.Context, _ harness.PermissionRequest) (harness.PermissionDecision, error) {
			return harness.AllowOnce, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		// Tool results contain the native JSON message object, while the SDK encodes
		// its opaque result bytes differently. Ignore the result for this query.
		var returned struct {
			Status          string
			External        *harness.ExternalDelivery
			ExternalPending *harness.ExternalPromptState
		}
		if err := json.Unmarshal([]byte(payload), &returned); err != nil {
			t.Fatalf("unreadable task_status receipt (%v): %q", err, payload)
		}
		return harness.BackgroundTask{Status: returned.Status, External: returned.External, ExternalPending: returned.ExternalPending}
	}
	wait := func(task harness.BackgroundTask, allowed ...string) harness.BackgroundTask {
		t.Helper()
		last := ""
		for {
			if task.Status != last {
				t.Logf("task %s: %s (%s)", task.ID, task.Status, task.Error)
				last = task.Status
			}
			for _, s := range allowed {
				if task.Status == s {
					return task
				}
			}
			if task.Status == "failed" || task.Status == "canceled" || task.BlockedReason != "" {
				t.Fatalf("task %s failed: %s (%s): %s", task.ID, task.Status, task.BlockedReason, task.Error)
			}
			select {
			case <-ctx.Done():
				t.Fatalf("task remained %s: %v", task.Status, ctx.Err())
			case <-time.After(30 * time.Millisecond):
			}
			var err error
			task, err = c.BackgroundTask(ctx, session.ID, task.ID)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	if permissions {
		task := issue("PERMISSION", "")
		sawExternal := false
		for {
			task = wait(task, "waiting_input", "completed")
			if task.Status == "completed" {
				break
			}
			intx := task.Interaction
			if intx == nil || len(intx.WaitingInputs) != 1 {
				t.Fatalf("invalid approval: %+v", intx)
			}
			intent := intx.WaitingInputs[0]
			preview, err := c.BackgroundPermission(ctx, session.ID, harness.BackgroundPermissionQuery{TaskID: task.ID, TaskVersion: task.Version, InteractionID: intx.ID, IntentID: intent.ID})
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(preview.ToolName, "external_acp/") {
				sawExternal = true
				stale := harness.TaskApproval{ID: intx.ID, TaskVersion: 1, Decision: harness.AllowOnce}
				if _, err := c.ApproveBackgroundTask(ctx, session.ID, task.ID, stale); err == nil {
					t.Fatal("stale ACP approval was accepted")
				}
				foreign, err := c.NewSession(ctx, cwd)
				if err != nil {
					t.Fatal(err)
				}
				valid := harness.TaskApproval{ID: intx.ID, TaskVersion: task.Version, Decision: harness.AllowOnce}
				if _, err := c.ApproveBackgroundTask(ctx, foreign.ID, task.ID, valid); err == nil {
					t.Fatal("approval was accepted from an unrelated session")
				}
				if view := queryStatus(task.ID); view.Status != "waiting_input" || view.External == nil || view.External.Workspace != session.CWD {
					t.Fatalf("parent could not inspect external approval: %+v", view)
				}
				if preview.ToolName != "external_acp/agy/check" || !strings.Contains(string(preview.Arguments), "marker.txt") {
					t.Fatalf("incorrect external permission: %+v", preview)
				}
				tree, err := c.TaskTree(ctx, session.ID, harness.TaskTreeQuery{})
				if err != nil {
					t.Fatal(err)
				}
				var found bool
				for _, node := range tree.Nodes {
					if node.TaskID == task.ID && node.Status == "waiting_input" && node.Waiting != nil {
						found = true
					}
				}
				if !found {
					t.Fatal("task tree omitted external approval")
				}
			}
			approval := harness.TaskApproval{ID: intx.ID, TaskVersion: task.Version, Decision: harness.AllowOnce}
			if strings.HasPrefix(preview.ToolName, "external_acp/") {
				if preview.SessionID != task.ChildSessionID || preview.ToolCallID != intent.ToolCallID || preview.ConfigVersion != intent.ConfigVersion || intx.TaskVersion != task.Version {
					t.Fatalf("invalid desktop permission preview: %+v", preview)
				}
				// The desktop submits reviewed per-intent decisions via the ACP
				// tasks/approve RPC, including the exact inspected intent version.
				approval.Decision = ""
				approval.Evidence, err = json.Marshal(map[string]any{"decisions": []any{map[string]any{"intentId": intent.ID, "version": intent.Version, "decision": harness.AllowOnce}}})
				if err != nil {
					t.Fatal(err)
				}
			}
			task, err = c.ApproveBackgroundTask(ctx, session.ID, task.ID, approval)
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(preview.ToolName, "external_acp/") {
				if _, err := c.ApproveBackgroundTask(ctx, session.ID, task.ID, harness.TaskApproval{ID: intx.ID, TaskVersion: intx.TaskVersion, Decision: harness.AllowOnce}); err == nil {
					t.Fatal("duplicate ACP approval was accepted")
				}
			}
		}
		if !sawExternal {
			t.Fatal("remote permission was not requested")
		}
		return
	}
	if !live {
		blocked := issue("BLOCK", "")
		held := wait(issue("BLOCK", ""), "running")
		queued := issue("should never run", "")
		assertWithoutReport := func(status string) {
			t.Helper()
			tree, err := c.TaskTree(ctx, session.ID, harness.TaskTreeQuery{})
			if err != nil {
				t.Fatal(err)
			}
			for _, node := range tree.Nodes {
				if node.TaskID == queued.ID && node.Status == status && node.OriginToolCallID != "" && node.External != nil && node.External.Agent == "agy" && node.External.Workspace == session.CWD && node.External.LastActivity == "" {
					return
				}
			}
			t.Fatalf("missing %s external task before workspace startup: %+v", status, tree.Nodes)
		}
		assertWithoutReport("pending")
		if _, err := c.CancelBackgroundTask(ctx, session.ID, queued.ID); err != nil {
			t.Fatal(err)
		}
		wait(queued, "canceled")
		assertWithoutReport("canceled")
		if _, err := c.CancelBackgroundTask(ctx, session.ID, held.ID); err != nil {
			t.Fatal(err)
		}
		wait(held, "canceled")
		first := wait(issue("read marker", ""), "completed")
		if !strings.Contains(string(first.Result), marker) {
			t.Fatalf("missing current workspace marker: %s", first.Result)
		}
		view := queryStatus(first.ID)
		if view.External == nil || view.External.Workspace != session.CWD || view.External.LastActivity == "" || len(view.External.Tests) != 1 || view.External.Tests[0].Status != "completed" || len(view.External.Changes) != 1 || view.External.Changes[0].Path != "fixture-result.txt" || view.External.Changes[0].Diff != "" {
			t.Fatalf("incorrect task_status delivery: %+v", view.External)
		}
		if first.External == nil || len(first.External.Changes) != 1 || !strings.Contains(first.External.Changes[0].Diff, "fixture change") {
			t.Fatalf("SDK detail omitted diff: %+v", first.External)
		}
		if view := queryStatus(blocked.ID); view.External == nil || view.External.LastActivity == "" {
			t.Fatalf("parent could not inspect active task: %+v", view.External)
		}
		if _, err := c.CancelBackgroundTask(ctx, session.ID, blocked.ID); err != nil {
			t.Fatal(err)
		}
		wait(blocked, "canceled")
		cancelled := queryStatus(blocked.ID)
		if p := cancelled.ExternalPending; p == nil || p.RunID != blocked.ID || p.SessionID == "" || p.ToolCallID == "" {
			t.Fatalf("missing uncertain prompt for canceled physical execution: %+v", p)
		}
		// Recovery may classify a lost worker as safely suspended before ACP's
		// independent prompt state has been examined by the host.
		suspended := harness.TaskTreeNode{Mode: "background", Status: "suspended", TaskID: blocked.ID, RootSessionID: session.ID, External: blocked.External,
			AllowedActions: []string{"cancel_subtree", "resume"}, Waiting: &harness.TaskTreeWaiting{Kind: "suspended", Resumable: true}}
		if err := c.background.externalActivity(ctx, harness.TaskActor{OwnerID: c.owner, SessionID: session.ID}, &suspended); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(suspended.AllowedActions, []string{"cancel_subtree"}) || suspended.Waiting.Resumable {
			t.Fatalf("pending external prompt was presented as resumable: %+v", suspended)
		}
		again := wait(issue("repeat marker", first.ID), "completed")
		if !strings.Contains(string(again.Result), "LOADED "+marker) {
			t.Fatalf("incorrect remote conversation: %s", again.Result)
		}
		return
	}
	first := wait(issue("Read only marker.txt in this working directory and reply with the exact content. Do not modify any files.", ""), "completed")
	if !strings.Contains(string(first.Result), marker) {
		t.Fatal("agy did not return the fixture content")
	}
	again := wait(issue("Reply with the exact marker from our previous turn, using only the conversation history.", first.ID), "completed")
	if !strings.Contains(string(again.Result), marker) {
		t.Fatal("agy followup did not return the fixture content")
	}
}

func TestBackgroundACPProcess(t *testing.T) {
	if os.Getenv("ACPTASK_FIXTURE") != "yes" {
		return
	}
	reader := bufio.NewScanner(os.Stdin)
	send := func(v any) {
		if err := json.NewEncoder(os.Stdout).Encode(v); err != nil {
			os.Exit(4)
		}
	}
	rid := ""
	loaded := false
	for reader.Scan() {
		var msg struct {
			ID     json.RawMessage
			Method string
			Params struct {
				CWD, SessionID string
				Prompt         []struct{ Text string }
			}
		}
		if err := json.Unmarshal(reader.Bytes(), &msg); err != nil {
			os.Exit(2)
		}
		out := map[string]any{}
		switch msg.Method {
		case "initialize":
			out["protocolVersion"] = 1
			out["agentCapabilities"] = map[string]bool{"loadSession": true}
		case "session/new":
			rid = rand.Text()
			out["sessionId"] = rid
		case "session/load":
			rid = msg.Params.SessionID
			loaded = true
		case "session/prompt":
			if msg.Params.SessionID != rid {
				os.Exit(3)
			}
			if msg.Params.Prompt[0].Text == "read marker" {
				if err := os.WriteFile("fixture-result.txt", []byte("fixture change\n"), 0600); err != nil {
					os.Exit(8)
				}
			}
			status := "completed"
			if msg.Params.Prompt[0].Text == "BLOCK" {
				status = "in_progress"
			}
			send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": rid, "update": map[string]any{"sessionUpdate": "tool_call", "toolCallId": "activity", "kind": "execute", "title": "go test ./...", "status": status}}})
			if status == "in_progress" {
				continue
			}
			if msg.Params.Prompt[0].Text == "PERMISSION" {
				send(map[string]any{"jsonrpc": "2.0", "id": "ask", "method": "session/request_permission", "params": map[string]any{"sessionId": rid, "toolCall": map[string]any{"toolCallId": "first", "title": "check", "rawInput": map[string]string{"filename": "marker.txt"}}, "options": []any{map[string]string{"optionId": "yes", "kind": "allow_once"}, map[string]string{"optionId": "no", "kind": "reject_once"}}}})
				if !reader.Scan() || !strings.Contains(string(reader.Bytes()), `"optionId":"yes"`) {
					os.Exit(7)
				}
			}
			data, err := os.ReadFile("marker.txt")
			if err != nil {
				os.Exit(5)
			}
			reply := string(data)
			if loaded {
				reply = "LOADED " + reply
			}
			send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": rid, "update": map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": reply}}}})
			out["stopReason"] = "end_turn"
		case "session/cancel":
			continue
		default:
			fmt.Fprintln(os.Stderr, "unexpected method")
			os.Exit(6)
		}
		send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": out})
	}
	os.Exit(0)
}
