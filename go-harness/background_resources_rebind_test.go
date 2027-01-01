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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/mcp"
)

// A team coordinator that reconnects reattaches the same client MCP server.
// Its checkpoint continues on that replacement connection only while the
// configuration and schema are identical; other sessions keep the exact
// generation they were pinned to.
func TestTeamSessionCheckpointAdoptsAnIdenticalReconnectedClientMCP(t *testing.T) {
	ctx := context.Background()
	f := newResourceFixture(t)
	manager, err := mcp.New(harness.MCPPolicy{AllowHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	cwd := t.TempDir()
	bind := func(owner string, server harness.MCPServer) {
		t.Helper()
		if err := manager.Bind(ctx, owner, "s", cwd, []harness.MCPServer{server}); err != nil {
			t.Fatal(err)
		}
	}
	bind("first", f.server)
	team := harness.RunRequest{Session: harness.Session{ID: "s", CWD: cwd, ApprovalMode: harness.ApprovalTeam}}
	ref, lease, err := executionMCPResources(ctx, manager, team, nil)
	if err != nil || ref == nil || lease == nil {
		t.Fatalf("first turn: %+v %v", ref, err)
	}
	_ = lease.Close()
	pinned, _ := json.Marshal(extensionState{Version: 1, MCPResources: ref})
	if err = manager.Release(ctx, "first", "s"); err != nil {
		t.Fatal(err)
	}
	bind("second", f.server)

	other := team
	other.Session.ApprovalMode = harness.ApprovalAsk
	if _, _, err = executionMCPResources(ctx, manager, other, pinned); !errors.Is(err, harness.ErrResourcesWaiting) {
		t.Fatalf("an ordinary session adopted a new connection: %v", err)
	}
	got, lease, err := executionMCPResources(ctx, manager, team, pinned)
	if err != nil || !sameMCPRef(got, ref) {
		t.Fatalf("team session resume: %+v %v", got, err)
	}
	_ = lease.Close()

	if err = manager.Release(ctx, "second", "s"); err != nil {
		t.Fatal(err)
	}
	changed := f.server
	changed.Headers = map[string]string{"X-Test-Secret": "another-connection-intent"}
	bind("third", changed)
	if _, _, err = executionMCPResources(ctx, manager, team, pinned); err == nil {
		t.Fatal("a changed MCP server was adopted")
	}
}

func newTwoStepWriteProvider(t *testing.T, observedMCP *[]bool, mu *sync.Mutex) *httptest.Server {
	t.Helper()
	var step atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Stream   bool `json:"stream"`
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
			Tools []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		hasMCP := false
		for _, item := range request.Tools {
			if strings.HasPrefix(item.Function.Name, "mcp_fixture_") || item.Function.Name == "tool_search" || item.Function.Name == "mcp_discover" {
				hasMCP = true
				break
			}
		}
		mu.Lock()
		*observedMCP = append(*observedMCP, hasMCP)
		mu.Unlock()

		isSecondTurn := false
		toolResults := 0
		for _, msg := range request.Messages {
			if msg.Role == "user" && strings.Contains(string(msg.Content), "SECOND_TURN") {
				isSecondTurn = true
			}
			if msg.Role == "tool" {
				toolResults++
			}
		}
		var callID, args string
		needTool := false
		if !isSecondTurn {
			switch toolResults {
			case 0:
				needTool = true
				callID = fmt.Sprintf("write-1-%d", step.Add(1))
				args = `{"path":"step1.txt","content":"first"}`
			case 1:
				needTool = true
				callID = fmt.Sprintf("write-2-%d", step.Add(1))
				args = `{"path":"step2.txt","content":"second"}`
			}
		}
		if !request.Stream {
			message := map[string]any{"role": "assistant", "content": "All done"}
			finish := "stop"
			if needTool {
				message["content"] = nil
				message["tool_calls"] = []any{map[string]any{"id": callID, "type": "function", "function": map[string]any{"name": "write_file", "arguments": args}}}
				finish = "tool_calls"
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "fixture", "object": "chat.completion", "choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": finish}}, "usage": map[string]int{"prompt_tokens": 10, "completion_tokens": 10, "total_tokens": 20}})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if needTool {
			raw, _ := json.Marshal(args)
			fmt.Fprintf(w, "data: {\"id\":\"fixture\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":%q,\"type\":\"function\",\"function\":{\"name\":\"write_file\",\"arguments\":%s}}]},\"finish_reason\":\"tool_calls\"}]}\n\n", callID, raw)
		} else {
			fmt.Fprint(w, "data: {\"id\":\"fixture\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"All done\"},\"finish_reason\":\"stop\"}]}\n\n")
		}
		fmt.Fprint(w, "data: {\"id\":\"fixture\",\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":10,\"total_tokens\":20}}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(server.Close)
	return server
}

// A channel-initiated (MCP-free) checkpoint must resume cleanly when opened in
// Desktop with client MCP servers attached, stay isolated from those MCP tools
// during the resumed run (and across subsequent suspensions back to the
// channel), and then make Desktop's MCP servers available on the next turn.
func TestMCPFreeCheckpointResumesWhenClientMCPAttachedAndNextTurnUsesMCP(t *testing.T) {
	runMCPFreeCheckpoint(t, EngineEino)
}
func TestBuiltinEngineMCPFreeCheckpoint(t *testing.T) {
	runMCPFreeCheckpoint(t, EngineADK)
}
func runMCPFreeCheckpoint(t *testing.T, engine string) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	f := newResourceFixture(t)
	var mu sync.Mutex
	var observedMCP []bool
	provider := newTwoStepWriteProvider(t, &observedMCP, &mu)
	cfg := Config{
		NewSessionEngine: engine,
		DataDir:          t.TempDir(),
		Provider:         "openai",
		Model:            "fixture",
		APIKey:           "fixture",
		BaseURL:          provider.URL + "/v1",
		PermissionMode:   harness.PermissionModeAsk,
		MCP:              harness.MCPPolicy{AllowHTTP: true},
	}
	c, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Error(err)
		}
	})
	cwd := t.TempDir()
	sess, err := c.NewSession(ctx, cwd)
	if err != nil {
		t.Fatal(err)
	}
	paused, err := c.Run(ctx, sess.ID, []harness.Content{{Type: "text", Text: "FIRST_TURN"}}, nil, func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
		return harness.PermissionCancelled, nil
	})
	if err != nil || paused.Execution == nil || paused.Execution.Status != harness.ExecutionWaitingInput || !paused.Execution.Resumable {
		t.Fatalf("initial pause=%+v err=%v", paused, err)
	}

	// Desktop attaches the existing MCP-free channel session with client MCP.
	if _, err = c.LoadSession(ctx, sess.ID, cwd, false, nil, f.server); err != nil {
		t.Fatal(err)
	}
	state, err := c.Execution(ctx, sess.ID, "")
	if err != nil || state.Status != harness.ExecutionWaitingInput || !state.Resumable || state.BlockedReason != "" {
		t.Fatalf("desktop execution precheck=%+v err=%v", state, err)
	}
	var approvals atomic.Int32
	resumed, err := c.ResumeExecution(ctx, sess.ID, harness.ResumeExecutionRequest{RunID: state.RunID, ExpectedVersion: state.Version}, nil, func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
		if approvals.Add(1) == 1 {
			return harness.AllowOnce, nil
		}
		return harness.PermissionCancelled, nil
	})
	if err != nil || resumed.Execution == nil || resumed.Execution.Status != harness.ExecutionWaitingInput || !resumed.Execution.Resumable {
		t.Fatalf("desktop resume to second wait=%+v err=%v", resumed, err)
	}
	if _, err = os.Stat(filepath.Join(cwd, "step1.txt")); err != nil {
		t.Fatalf("step1.txt not written: %v", err)
	}

	// Switch back to channel (no MCP) and finish the second pending approval.
	if _, err = c.LoadSession(ctx, sess.ID, cwd, false, nil); err != nil {
		t.Fatal(err)
	}
	state, err = c.Execution(ctx, sess.ID, "")
	if err != nil || state.Status != harness.ExecutionWaitingInput || !state.Resumable {
		t.Fatalf("channel execution precheck=%+v err=%v", state, err)
	}
	finished, err := c.ResumeExecution(ctx, sess.ID, harness.ResumeExecutionRequest{RunID: state.RunID, ExpectedVersion: state.Version}, nil, func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
		return harness.AllowOnce, nil
	})
	if err != nil || finished.Execution == nil || finished.Execution.Status != harness.ExecutionCompleted {
		t.Fatalf("channel finish=%+v err=%v", finished, err)
	}
	if _, err = os.Stat(filepath.Join(cwd, "step2.txt")); err != nil {
		t.Fatalf("step2.txt not written: %v", err)
	}
	mu.Lock()
	for i, seen := range observedMCP {
		if seen {
			mu.Unlock()
			t.Fatalf("MCP tools leaked into MCP-free resumed run at model call %d: %v", i, observedMCP)
		}
	}
	callsBeforeNextTurn := len(observedMCP)
	mu.Unlock()

	// Next new turn in Desktop (pinned == nil) should expose client MCP normally.
	if _, err = c.LoadSession(ctx, sess.ID, cwd, false, nil, f.server); err != nil {
		t.Fatal(err)
	}
	nextTurn, err := c.Run(ctx, sess.ID, []harness.Content{{Type: "text", Text: "SECOND_TURN"}}, nil, nil)
	if err != nil || nextTurn.Execution == nil || nextTurn.Execution.Status != harness.ExecutionCompleted {
		t.Fatalf("second turn=%+v err=%v", nextTurn, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(observedMCP) <= callsBeforeNextTurn || !observedMCP[len(observedMCP)-1] {
		t.Fatalf("expected Desktop MCP tools on new turn, observed=%v", observedMCP)
	}
}

// When a checkpoint actually pins MCP resources (ref != nil), Execution reports
// Resumable=false and ResumeExecution rejects BEFORE prompting for permission
// or burning a new execution attempt.
func TestMCPBoundCheckpointPrecheckBlocksBeforeApprovalAndAttempt(t *testing.T) {
	runMCPBoundCheckpoint(t, EngineEino)
}
func TestBuiltinEngineMCPBoundCheckpoint(t *testing.T) {
	runMCPBoundCheckpoint(t, EngineADK)
}
func runMCPBoundCheckpoint(t *testing.T, engine string) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	f := newResourceFixture(t)
	var mu sync.Mutex
	var observedMCP []bool
	provider := newTwoStepWriteProvider(t, &observedMCP, &mu)
	cfg := Config{
		NewSessionEngine: engine,
		DataDir:          t.TempDir(),
		Provider:         "openai",
		Model:            "fixture",
		APIKey:           "fixture",
		BaseURL:          provider.URL + "/v1",
		PermissionMode:   harness.PermissionModeAsk,
		MCP:              harness.MCPPolicy{AllowHTTP: true},
	}
	c, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Error(err)
		}
	})
	cwd := t.TempDir()
	sess, err := c.NewSession(ctx, cwd, f.server)
	if err != nil {
		t.Fatal(err)
	}
	paused, err := c.Run(ctx, sess.ID, []harness.Content{{Type: "text", Text: "FIRST_TURN"}}, nil, func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
		return harness.PermissionCancelled, nil
	})
	if err != nil || paused.Execution == nil || paused.Execution.Status != harness.ExecutionWaitingInput || !paused.Execution.Resumable {
		t.Fatalf("initial pause=%+v err=%v", paused, err)
	}
	countAttempts := func() int {
		t.Helper()
		var n int
		if err := c.store.DB().QueryRowContext(ctx, `SELECT count(*) FROM harness_execution_attempts WHERE run_id=?`, paused.Execution.RunID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	attemptsBefore := countAttempts()

	// Incompatible MCP configuration change.
	changed := f.server
	changed.Headers = map[string]string{"X-Test-Secret": "different-secret"}
	if _, err = c.LoadSession(ctx, sess.ID, cwd, false, nil, changed); err != nil {
		t.Fatal(err)
	}
	state, err := c.Execution(ctx, sess.ID, "")
	if err != nil || state.Status != harness.ExecutionWaitingInput || state.Resumable || state.BlockedReason != harness.ErrResourcesIncompatible.Error() {
		t.Fatalf("incompatible precheck=%+v err=%v", state, err)
	}
	var approveCalls atomic.Int32
	_, err = c.ResumeExecution(ctx, sess.ID, harness.ResumeExecutionRequest{RunID: state.RunID, ExpectedVersion: state.Version}, nil, func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
		approveCalls.Add(1)
		return harness.AllowOnce, nil
	})
	if !errors.Is(err, harness.ErrResourcesIncompatible) {
		t.Fatalf("incompatible resume err=%v", err)
	}
	if approveCalls.Load() != 0 || countAttempts() != attemptsBefore {
		t.Fatalf("incompatible resume prompted or burned attempt: approvals=%d attempts=%d->%d", approveCalls.Load(), attemptsBefore, countAttempts())
	}

	// Disconnected / missing MCP server (e.g. channel side loading a Desktop MCP run).
	if _, err = c.LoadSession(ctx, sess.ID, cwd, false, nil); err != nil {
		t.Fatal(err)
	}
	state, err = c.Execution(ctx, sess.ID, "")
	if err != nil || state.Status != harness.ExecutionWaitingInput || state.Resumable || state.BlockedReason != harness.ErrResourcesWaiting.Error() {
		t.Fatalf("missing MCP precheck=%+v err=%v", state, err)
	}
	_, err = c.ResumeExecution(ctx, sess.ID, harness.ResumeExecutionRequest{RunID: state.RunID, ExpectedVersion: state.Version}, nil, func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
		approveCalls.Add(1)
		return harness.AllowOnce, nil
	})
	if !errors.Is(err, harness.ErrResourcesWaiting) {
		t.Fatalf("missing MCP resume err=%v", err)
	}
	if approveCalls.Load() != 0 || countAttempts() != attemptsBefore {
		t.Fatalf("missing MCP resume prompted or burned attempt: approvals=%d attempts=%d->%d", approveCalls.Load(), attemptsBefore, countAttempts())
	}
}
