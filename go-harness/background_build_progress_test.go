package deerflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/acp/protocol"
)

// Both child processes stay alive until the test explicitly releases the build
// or stops the sibling through ACP. A listening socket proves process cleanup.
func TestBackgroundBuildProcess(t *testing.T) {
	if os.Getenv("DEERFLOW_BUILD_TEST_PROCESS") != "1" {
		return
	}
	role := os.Args[len(os.Args)-1]
	if role == "sibling" {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		if err = os.WriteFile("sibling.addr", []byte(listener.Addr().String()), 0600); err != nil {
			t.Fatal(err)
		}
		fmt.Println("sibling ready")
		for {
			conn, err := listener.Accept()
			if err != nil {
				t.Fatal(err)
			}
			conn.Close()
		}
	}
	fmt.Println("compiling build fixture")
	for {
		if _, err := os.Stat("release-build"); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := os.WriteFile("build.out", []byte("complete"), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestACPWaitingBuildProgressAndSiblingStop(t *testing.T) {
	workspace := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cfg := harness.SandboxConfig{Enabled: true, Provider: harness.SandboxLocal, AllowedExecutables: []string{exe},
		Environment: map[string]string{"DEERFLOW_BUILD_TEST_PROCESS": "1"}, Limits: harness.CommandLimits{Timeout: time.Second}}
	command := func(role string) map[string]any {
		return map[string]any{"executable": exe, "args": []string{"-test.run=^TestBackgroundBuildProcess$", "--", role}, "timeout_seconds": 1}
	}
	runParkedBuild(t, workspace, cfg, command("build"), command("sibling"), "compiling build fixture", 1200*time.Millisecond, func() {
		if err := os.WriteFile(filepath.Join(workspace, "release-build"), nil, 0600); err != nil {
			t.Fatal(err)
		}
	})
	if data, err := os.ReadFile(filepath.Join(workspace, "build.out")); err != nil || string(data) != "complete" {
		t.Fatalf("build output %q: %v", data, err)
	}
}

func runParkedBuild(t *testing.T, workspace string, sandbox harness.SandboxConfig, build, sibling map[string]any, expectedOutput string, minElapsed time.Duration, release func()) {
	t.Helper()
	ctx := t.Context()
	tools := map[string]map[string]any{"builder": build, "sibling": sibling}
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model    string
			Stream   bool
			Messages []struct {
				Role    string
				Content json.RawMessage
				Call    string `json:"tool_call_id"`
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		results := map[string]string{}
		for _, msg := range req.Messages {
			if msg.Role == "tool" {
				var value string
				if err := json.Unmarshal(msg.Content, &value); err != nil {
					t.Error(err)
					return
				}
				results[msg.Call] = value
			}
		}
		call := func(id, name string, args any) {
			data, err := json.Marshal(args)
			if err != nil {
				t.Error(err)
				return
			}
			writeTreeModelResponse(w, req.Stream, map[string]any{"role": "assistant", "tool_calls": []any{
				map[string]any{"index": 0, "id": id, "type": "function", "function": map[string]string{"name": name, "arguments": string(data)}},
			}}, "tool_calls")
		}
		if req.Model == "parent" {
			for _, role := range []string{"builder", "sibling"} {
				if _, ok := results["submit-"+role]; !ok {
					call("submit-"+role, "background_agent", map[string]string{"role": role, "instruction": "Run the " + role + " command"})
					return
				}
			}
			if _, ok := results["wait-builder"]; !ok {
				var task harness.BackgroundTask
				if err := json.Unmarshal([]byte(results["submit-builder"]), &task); err != nil || task.ID == "" {
					t.Errorf("invalid builder submission: %s", results["submit-builder"])
				} else {
					call("wait-builder", "task_wait", map[string]any{"taskId": task.ID, "afterVersion": task.Version})
					return
				}
			}
		} else if cmd, ok := tools[req.Model]; ok {
			result, done := results["command-"+req.Model]
			if !done {
				call("command-"+req.Model, "execute", cmd)
				return
			}
			var receipt harness.CommandSnapshot
			if err := json.Unmarshal([]byte(result), &receipt); err != nil || receipt.ExitCode == nil || *receipt.ExitCode != 0 {
				t.Errorf("%s command failed: %.1900s", req.Model, result)
			}
		}
		writeTreeModelResponse(w, req.Stream, map[string]any{"role": "assistant", "content": "finished " + req.Model}, "stop")
	}))
	t.Cleanup(provider.Close)
	concurrent := 2
	limits := harness.BudgetLimits{MaxModelCalls: 20, MaxToolCalls: 12, MaxTokens: 1000000}
	cfg := Config{DataDir: t.TempDir(), Provider: "openai", Model: "parent", APIKey: "fixture", BaseURL: provider.URL + "/v1",
		Sandbox: sandbox, BackgroundWorkers: 2, PermissionMode: harness.PermissionModeFullAccess, Budget: &limits,
		ModelOutputLimits: fixtureModelOutputLimits(256, "parent", "builder", "sibling"), ModelRoutes: map[string]harness.ModelRoute{},
		Subagents: &harness.SubagentsConfig{MaxConcurrent: &concurrent, CustomAgents: map[string]harness.AgentConfig{}}}
	roleTimeout := 1.0 // A background worker also ignores the foreground role timer.
	for role := range tools {
		cfg.ModelRoutes[role] = harness.ModelRoute{Provider: "openai", Model: role, BaseURL: provider.URL + "/v1", APIKey: "fixture"}
		cfg.Subagents.CustomAgents[role] = harness.AgentConfig{Description: role, SystemPrompt: "Run the command", Model: role, Tools: []string{"execute"}, TimeoutSeconds: &roleTimeout}
	}
	client, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Error(err)
		}
	})
	targets := make(chan string, 2)
	peer := connectBackgroundACP(t, ctx, client, func(_ context.Context, method string, raw json.RawMessage) (any, error) {
		if method == "_deerflow/steering/target" {
			var target struct{ RunID string }
			if err := json.Unmarshal(raw, &target); err != nil {
				return nil, err
			}
			targets <- target.RunID
		}
		return nil, nil
	})
	var session struct{ SessionID string }
	if err = peer.Call(ctx, "session/new", map[string]any{"cwd": workspace, "mcpServers": []any{}}, &session); err != nil {
		t.Fatal(err)
	}
	promptDone := make(chan error, 1)
	var prompt continuationACPResponse
	go func() {
		promptDone <- peer.Call(ctx, "session/prompt", map[string]any{"sessionId": session.SessionID, "prompt": []harness.Content{{Type: "text", Text: "Start two workers and wait for the builder."}},
			"_meta": map[string]any{"deerflow": map[string]string{"promptId": "parked-build"}}}, &prompt)
	}()
	var run string
	select {
	case run = <-targets:
	case err := <-promptDone:
		t.Fatalf("prompt ended before binding: %v", err)
	case <-time.After(40 * time.Second):
		t.Fatal("no foreground binding")
	}
	scope := map[string]any{"sessionId": session.SessionID, "runId": run}
	var state harness.ExecutionState
	getState := func() {
		t.Helper()
		if err := peer.Call(ctx, "_deerflow/executions/get", scope, &state); err != nil {
			t.Fatal(err)
		}
	}
	tree := func() map[string]harness.TaskTreeNode {
		t.Helper()
		var page harness.TaskTreePage
		if err := peer.Call(ctx, "_deerflow/tasks/tree", map[string]any{"sessionId": session.SessionID, "rootId": run}, &page); err != nil {
			t.Fatal(err)
		}
		children := map[string]harness.TaskTreeNode{}
		for _, n := range page.Nodes {
			if n.Mode == "background" {
				children[n.Model] = n
			}
		}
		return children
	}
	deadline := time.Now().Add(minElapsed + 60*time.Second)
	var builder, other harness.TaskTreeNode
	for {
		getState()
		nodes := tree()
		builder, other = nodes["builder"], nodes["sibling"]
		if state.Status == harness.ExecutionWaitingInput && builder.Command != nil && builder.Command.Tail != "" && other.Command != nil &&
			strings.Contains(builder.Command.Tail, expectedOutput) && strings.Contains(other.Command.Tail, "sibling ready") &&
			time.Since(builder.Command.StartedAt) >= minElapsed {
			break
		}
		if time.Now().After(deadline) || state.Status == harness.ExecutionCompleted || builder.Status == "completed" || builder.Status == "failed" || other.Status == "failed" {
			t.Fatalf("waiting for concurrent commands: parent=%s, nodes=%+v", state.Status, nodes)
		}
		time.Sleep(150 * time.Millisecond)
	}
	submit := map[string]any{"sessionId": session.SessionID, "runId": run, "expectedVersion": state.Version,
		"requestId": "7bb3d093-07bf-4eb4-95f2-a6878a0e8d06", "text": "检查下构建完成了吗？", "progressReplies": true}
	var answer, replay harness.SteeringRecord
	start := time.Now()
	if err = peer.Call(ctx, "_deerflow/steering/submit", submit, &answer); err != nil || answer.Status != "answered" || answer.Reply == nil || !strings.Contains(answer.Reply.Text, expectedOutput) || !strings.Contains(answer.Reply.Text, "最近输出") {
		t.Fatalf("parked progress: %+v %v", answer, err)
	}
	t.Logf("progress reply after %s, latency %s: %s", time.Since(builder.Command.StartedAt).Round(time.Millisecond), time.Since(start).Round(time.Millisecond), answer.Reply.Text)
	if err = peer.Call(ctx, "_deerflow/steering/submit", submit, &replay); err != nil || replay.Reply == nil || *replay.Reply != *answer.Reply || replay.Sequence != answer.Sequence {
		t.Fatalf("replayed response changed: %+v %v", replay, err)
	}
	var legacy harness.SteeringRecord
	delete(submit, "progressReplies")
	submit["requestId"] = "3e8722e5-0bd9-4d1e-9084-74ff31ea328d"
	if err = peer.Call(ctx, "_deerflow/steering/submit", submit, &legacy); err != nil || legacy.Status != "accepted" || legacy.Reply != nil {
		t.Fatalf("legacy client steering: %+v %v", legacy, err)
	}
	address, err := os.ReadFile(filepath.Join(workspace, "sibling.addr"))
	if err != nil {
		t.Fatal(err)
	}
	dial := func() error {
		conn, err := net.DialTimeout("tcp", string(address), time.Second)
		if err == nil {
			conn.Close()
		}
		return err
	}
	if err = dial(); err != nil {
		t.Fatalf("sibling not listening before stop: %v", err)
	}
	var stopped harness.TaskTreeNode
	stopSibling := func(n harness.TaskTreeNode) error {
		return peer.Call(ctx, "_deerflow/tasks/tree/cancel", map[string]any{"sessionId": session.SessionID, "rootId": n.RootID, "nodeId": n.ID, "expectedVersion": n.Version}, &stopped)
	}
	other = tree()["sibling"]
	err = stopSibling(other)
	var conflict *protocol.Error
	if errors.As(err, &conflict) && conflict.Code == -32021 {
		// A progress update can advance the version between tree and cancel.
		// Retry once only for a newer snapshot of the same running command.
		current := tree()["sibling"]
		if current.ID == other.ID && current.RootID == other.RootID && current.Version > other.Version &&
			current.Command != nil && other.Command != nil && current.Command.State == harness.CommandRunning &&
			current.Command.StartedAt.Equal(other.Command.StartedAt) {
			err = stopSibling(current)
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	nodes := tree()
	cleanupDeadline := time.Now().Add(15 * time.Second)
	for nodes["sibling"].Status == "cancelling" && time.Now().Before(cleanupDeadline) {
		time.Sleep(50 * time.Millisecond)
		nodes = tree()
	}
	if dial() == nil || nodes["sibling"].Status != "canceled" && nodes["sibling"].Status != "cancelled" || nodes["builder"].Command == nil ||
		nodes["builder"].Command.State != harness.CommandRunning || !nodes["builder"].Command.StartedAt.Equal(builder.Command.StartedAt) {
		t.Fatalf("stop did not isolate processes: %+v", nodes)
	}
	t.Logf("stopped sibling %s; builder %s still running in the same attempt", other.ID, builder.ID)
	release()
	select {
	case err = <-promptDone:
		if err != nil || prompt.StopReason != "end_turn" {
			t.Fatalf("foreground finish: %+v %v", prompt, err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// The ACP prompt returns its durable checkpoint. The host automatically
	// resumes the same execution when its last dependency becomes terminal.
	var task harness.BackgroundTask
	taskParams := map[string]any{"sessionId": session.SessionID, "taskId": builder.TaskID}
	if err := peer.Call(ctx, "_deerflow/tasks/get", taskParams, &task); err != nil {
		t.Fatal(err)
	}
	for task.Status == "running" || task.Status == "pending" {
		taskParams["afterVersion"] = task.Version
		if err := peer.Call(ctx, "_deerflow/tasks/wait", taskParams, &task); err != nil {
			t.Fatal(err)
		}
	}
	if task.Status != "completed" {
		t.Fatalf("builder ended: %+v", task)
	}
	getState()
	resumeDeadline := time.Now().Add(30 * time.Second)
	for state.Status != harness.ExecutionCompleted && time.Now().Before(resumeDeadline) {
		time.Sleep(100 * time.Millisecond)
		getState()
	}
	if state.Status != harness.ExecutionCompleted || tree()["builder"].Status != "completed" {
		t.Fatalf("foreground/worker did not finish: %s", state.Status)
	}
	var history harness.SteeringList
	if err = peer.Call(ctx, "_deerflow/steering/list", scope, &history); err != nil || len(history.Items) != 2 || history.Items[0].Reply == nil || *history.Items[0].Reply != *answer.Reply || history.Items[1].Status != "applied" {
		t.Fatalf("restored answer: %+v %v", history, err)
	}
	t.Logf("original foreground and builder completed after %s", time.Since(builder.Command.StartedAt).Round(time.Millisecond))
}
