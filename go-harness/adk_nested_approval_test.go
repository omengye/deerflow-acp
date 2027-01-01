package deerflow

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

type nestedApprovalCall struct {
	model, name, id, args string
}

var nestedApprovalCalls = []nestedApprovalCall{
	{"leadmodel", "task", "assign-scout", `{"subagent_type":"scout","prompt":"SCOUT_PRIVATE_JOB"}`},
	{"scout", "task", "assign-writer", `{"subagent_type":"writer","prompt":"WRITER_PRIVATE_JOB"}`},
	{"writer", "write_file", "write-once", `{"path":"decision.txt","content":"LEAF_PRIVATE_VALUE"}`},
}

type nestedApprovalProvider struct {
	t     *testing.T
	mode  string
	mu    sync.Mutex
	order []string
}

func (p *nestedApprovalProvider) calls() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.order)
}

func (p *nestedApprovalProvider) summary(role string) string {
	if p.mode == "reject" {
		return "rejected-" + role
	}
	return "complete-" + role
}

// Use the real OpenAI request/response path so history checks also cover the
// provider projection of each restored ADK session.
func (p *nestedApprovalProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var q struct {
		Model    string
		Stream   bool
		Tools    []struct{ Function struct{ Name string } }
		Messages []struct {
			Role       string
			Content    json.RawMessage
			ToolCallID string `json:"tool_call_id"`
			ToolCalls  []struct {
				ID       string
				Function struct{ Arguments string }
			} `json:"tool_calls"`
		}
	}
	if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
		p.t.Error(err)
		http.Error(w, "invalid fixture request", http.StatusBadRequest)
		return
	}
	depth := slices.IndexFunc(nestedApprovalCalls, func(c nestedApprovalCall) bool { return c.model == q.Model })
	if depth < 0 {
		p.t.Errorf("unexpected role %s", q.Model)
		http.Error(w, "unknown model", http.StatusBadRequest)
		return
	}
	p.mu.Lock()
	returning := slices.Contains(p.order, q.Model)
	p.order = append(p.order, q.Model)
	p.mu.Unlock()
	call := nestedApprovalCalls[depth]
	raw, err := json.Marshal(q.Messages)
	if err != nil {
		p.t.Error(err)
		http.Error(w, "invalid messages", 400)
		return
	}
	history := string(raw)
	if strings.Contains(history, "adk_request_confirmation") {
		p.t.Errorf("ADK approval escaped into %s history", q.Model)
	}
	for i, marker := range []string{"ROOT_PRIVATE_INPUT", "SCOUT_PRIVATE_POLICY", "WRITER_PRIVATE_POLICY"} {
		if strings.Contains(history, marker) != (i == depth) {
			p.t.Errorf("%s incorrect prompt visibility for %s", q.Model, marker)
		}
	}
	if (depth == 1 && !strings.Contains(history, "SCOUT_PRIVATE_JOB")) || (depth == 2 && (!strings.Contains(history, "WRITER_PRIVATE_JOB") || strings.Contains(history, "SCOUT_PRIVATE_JOB"))) {
		p.t.Errorf("%s lost private assignment or inherited an ancestor's assignment (returning=%t, scout=%t, writer=%t)", q.Model, returning, strings.Contains(history, "SCOUT_PRIVATE_JOB"), strings.Contains(history, "WRITER_PRIVATE_JOB"))
	}
	if depth < 2 && (strings.Contains(history, "LEAF_PRIVATE_VALUE") || strings.Contains(history, "decision.txt")) || depth == 0 && (strings.Contains(history, "WRITER_PRIVATE_JOB") || strings.Contains(history, p.summary("writer"))) {
		p.t.Errorf("%s saw a descendant's private history", q.Model)
	}
	offered := map[string]bool{}
	for _, t := range q.Tools {
		name := t.Function.Name
		offered[name] = true
		if depth > 0 && name != "write_file" && !(depth == 1 && name == "task") {
			p.t.Errorf("unexpected %s tool: %s", q.Model, name)
		}
	}
	if depth > 0 && offered["write_file"] != (p.mode != "parent_denied") {
		p.t.Errorf("%s write scope = %t", q.Model, offered["write_file"])
	}
	var requests, results []string
	var content string
	for _, msg := range q.Messages {
		for _, fc := range msg.ToolCalls {
			requests = append(requests, fc.ID)
		}
		if msg.Role == "tool" {
			results = append(results, msg.ToolCallID)
			content = string(msg.Content)
		}
	}
	if !returning {
		if len(results)+len(requests) != 0 {
			p.t.Errorf("initial %s received other role tool history", q.Model)
		}
		if !offered[call.name] && !(depth == 2 && p.mode == "parent_denied") {
			p.t.Errorf("missing %s tool for %s", call.name, q.Model)
		}
		// In parent_denied the writer deliberately calls an unoffered tool.
		skillToolResponse(w, q.Stream, call.name, call.args, "", call.id)
		return
	}
	if !slices.Equal(requests, []string{call.id}) || !slices.Equal(results, []string{call.id}) {
		p.t.Errorf("%s history calls=%v results=%v", q.Model, requests, results)
	}
	if depth == 1 && p.mode == "cancel_writer" || depth == 0 && p.mode == "cancel_scout" {
		if !strings.Contains(strings.ToLower(content), "cancel") {
			p.t.Errorf("%s did not see child cancellation: %s", q.Model, content)
		}
	} else if depth < 2 && p.mode != "parent_denied" && !strings.Contains(content, p.summary(nestedApprovalCalls[depth+1].model)) {
		p.t.Errorf("%s lost direct child result: %s", q.Model, content)
	}
	if depth == 2 && p.mode == "reject" && !strings.Contains(strings.ToLower(content), "reject") && !strings.Contains(strings.ToLower(content), "denied") {
		p.t.Errorf("writer did not receive its denial: %s", content)
	}
	skillToolResponse(w, q.Stream, "", "", p.summary(q.Model))
}

func nestedApprovalConfig(t *testing.T, model *nestedApprovalProvider) Config {
	t.Helper()
	srv := httptest.NewServer(model)
	t.Cleanup(srv.Close)
	concurrency, depth, tasks := 1, 2, 2
	limits := harness.BudgetLimits{MaxModelCalls: 6, MaxToolCalls: 3, MaxTokens: 100000}
	cfg := Config{
		NewSessionEngine: EngineADK, PermissionMode: harness.PermissionModeAsk, DataDir: t.TempDir(),
		Provider: "openai", Model: "leadmodel", BaseURL: srv.URL + "/v1", APIKey: "fixture",
		ModelRoutes: map[string]harness.ModelRoute{}, ModelOutputLimits: fixtureModelOutputLimits(128, "leadmodel", "scout", "writer"),
		Budget:    &limits,
		Subagents: &harness.SubagentsConfig{MaxConcurrent: &concurrency, MaxDepth: &depth, MaxTasksPerRoot: &tasks, CustomAgents: map[string]harness.AgentConfig{}},
	}
	for _, name := range []string{"scout", "writer"} {
		role := harness.AgentConfig{Model: name, Description: "scoped role", SystemPrompt: strings.ToUpper(name) + "_PRIVATE_POLICY", Tools: []string{"write_file"}}
		if name == "scout" {
			role.Tools = append(role.Tools, "task")
			role.DelegateTo = []string{"writer"}
			if model.mode == "parent_denied" {
				role.DisallowedTools = []string{"write_file"}
			}
		}
		cfg.Subagents.CustomAgents[name] = role
		cfg.ModelRoutes[name] = harness.ModelRoute{Provider: "openai", Model: name, APIKey: "fixture", BaseURL: cfg.BaseURL}
	}
	return cfg
}

// A disconnected approval is left pending. Reopen the entire SDK, answer
// exactly that request and disconnect again when the next role asks.
func TestSDKADKNestedApprovalReopen(t *testing.T) {
	for _, mode := range []string{"approve", "reject", "cancel", "cancel_writer", "cancel_scout", "parent_denied"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			model := &nestedApprovalProvider{t: t, mode: mode}
			cfg := nestedApprovalConfig(t, model)
			c := openEngineTest(t, cfg)
			defer func() { _ = c.Close() }()
			workspace := t.TempDir()
			sess, err := c.NewSession(ctx, workspace)
			if err != nil {
				t.Fatal(err)
			}
			otherWD := t.TempDir()
			other, err := c.NewSession(ctx, otherWD)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(workspace, "decision.txt")
			absent := func() {
				t.Helper()
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("write before authority: %v", err)
				}
			}
			reopen := func() {
				t.Helper()
				if err := c.Close(); err != nil {
					t.Fatal(err)
				}
				c = openEngineTest(t, cfg)
				if _, err := c.LoadSession(ctx, sess.ID, workspace, false, nil); err != nil {
					t.Fatal(err)
				}
				if _, err := c.LoadSession(ctx, other.ID, otherWD, false, nil); err != nil {
					t.Fatal(err)
				}
			}
			var active string
			var offered atomic.Int32
			var pending harness.ExecutionInteraction
			answer := func(stage int, choice harness.PermissionDecision) harness.PermissionHandler {
				return func(_ context.Context, p harness.PermissionRequest) (harness.PermissionDecision, error) {
					i := int(offered.Add(1)) - 1
					if i < stage || i > stage+1 || i >= len(nestedApprovalCalls) || (mode == "parent_denied" && i == 2) {
						t.Errorf("approval outside expected stage %d: %s/%s", stage, p.ToolName, p.ToolCallID)
						return harness.RejectOnce, harness.ErrPermissionDenied
					}
					want := nestedApprovalCalls[i]
					var gotArgs, wantArgs map[string]string
					if p.SessionID != sess.ID || p.RunID == "" || active != "" && p.RunID != active || p.ToolName != want.name || p.ToolCallID != want.id ||
						!p.TrustedBuiltin || p.MCPServer != "" || p.MCPTool != "" ||
						json.Unmarshal(p.Arguments, &gotArgs) != nil || json.Unmarshal([]byte(want.args), &wantArgs) != nil || !maps.Equal(gotArgs, wantArgs) {
						t.Errorf("approval binding mismatch at %d: session=%s run=%s tool=%s id=%s args=%s", i, p.SessionID, p.RunID, p.ToolName, p.ToolCallID, p.Arguments)
						return harness.RejectOnce, harness.ErrPermissionDenied
					}
					if i > 0 && (!p.RequiresHuman || !p.OnceOnly || p.CanRememberWorkspace || p.CanRefreshSecrets) {
						t.Error("delegated permission offered workspace or secret authority")
						return harness.RejectOnce, harness.ErrPermissionDenied
					}
					if i == stage {
						if p.ID != pending.ID || p.ConfigVersion != pending.ConfigVersion || fmt.Sprintf("%x", sha256.Sum256(p.Arguments)) != pending.ArgumentsDigest {
							t.Errorf("stage %d approval no longer matches its persisted intent", stage)
							return harness.RejectOnce, harness.ErrPermissionDenied
						}
						return choice, nil
					}
					return harness.PermissionCancelled, nil
				}
			}
			result, err := c.Run(ctx, sess.ID, []harness.Content{{Type: "text", Text: "ROOT_PRIVATE_INPUT"}}, nil, answer(-1, harness.PermissionCancelled))
			if err != nil || result.Execution == nil || result.Execution.RunID == "" || offered.Load() != 1 {
				t.Fatalf("first pause: %+v err=%v", result.Execution, err)
			}
			active = result.Execution.RunID
			input := result.Execution.InputID
			rejectBad := func(id string, req harness.ResumeExecutionRequest) {
				t.Helper()
				before := model.calls()
				_, err := c.ResumeExecution(ctx, id, req, nil, func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
					t.Errorf("stale or mismatched approval reached the permission handler")
					return harness.RejectOnce, harness.ErrPermissionDenied
				})
				if err == nil || id == sess.ID && !errors.Is(err, harness.ErrExecutionConflict) || !slices.Equal(before, model.calls()) {
					t.Fatalf("accepted mismatched resume %s/%+v: %v", id, req, err)
				}
			}
			seen := map[string]bool{}
			var last harness.ResumeExecutionRequest
			for i, want := range nestedApprovalCalls {
				if mode == "parent_denied" && i == 2 {
					break
				}
				absent()
				s := result.Execution
				if s == nil || s.RunID != active || s.InputID != input || s.Status != harness.ExecutionWaitingInput || !s.Resumable || len(s.WaitingInputs) != 1 || s.Attempt != int64(i+1) {
					t.Fatalf("stage %d missing durable approval: %+v err=%v calls=%v", i, s, err, model.calls())
				}
				waiting := s.WaitingInputs[0]
				if waiting.ID == "" || seen[waiting.ID] || waiting.ToolCallID != want.id || waiting.ToolName != want.name || waiting.ArgumentsDigest == "" {
					t.Fatalf("stage %d approval mismatch: %+v", i, waiting)
				}
				seen[waiting.ID] = true
				pending = waiting
				reopen()
				state, err := c.Execution(ctx, sess.ID, active)
				if err != nil || !state.Resumable || state.Version != s.Version || state.Status != harness.ExecutionWaitingInput || !slices.Equal(state.WaitingInputs, s.WaitingInputs) {
					t.Fatalf("stage %d reopen: %+v err=%v", i, state, err)
				}
				order := []string{"leadmodel", "scout", "writer"}
				if !slices.Equal(model.calls(), order[:i+1]) {
					t.Fatalf("stage %d replay or early activation: %v", i, model.calls())
				}
				req := harness.ResumeExecutionRequest{RunID: active, ExpectedVersion: state.Version}
				last = req
				rejectBad(other.ID, req)
				rejectBad(sess.ID, harness.ResumeExecutionRequest{RunID: active, ExpectedVersion: state.Version + 1})
				absent()
				if mode == "cancel" && i == 2 {
					terminal, e := c.CancelExecution(ctx, sess.ID, harness.CancelExecutionRequest{RunID: active, ExpectedVersion: state.Version})
					if e != nil || terminal.Status != harness.ExecutionCancelled || terminal.Resumable {
						t.Fatalf("cancel=%+v err=%v", terminal, e)
					}
					result.Execution = &terminal
				} else if strings.HasPrefix(mode, "cancel_") && i == 2 {
					next := stopNestedRole(t, ctx, c, sess.ID, req, strings.TrimPrefix(mode, "cancel_"))
					rejectBad(sess.ID, req)
					reopen()
					result, err = c.ResumeExecution(ctx, sess.ID, next, nil, func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
						t.Error("stopped role requested another grant")
						return harness.RejectOnce, harness.ErrPermissionDenied
					})
					if err != nil {
						t.Fatalf("resume after role stop: %+v err=%v calls=%v", result.Execution, err, model.calls())
					}
					last = next
					rejectBad(sess.ID, next)
				} else {
					choice := harness.AllowOnce
					if mode == "reject" && i == 2 {
						choice = harness.RejectOnce
					}
					offered.Store(int32(i))
					result, err = c.ResumeExecution(ctx, sess.ID, req, nil, answer(i, choice))
					expected := i + 1
					if i < 2 && !(i == 1 && mode == "parent_denied") {
						expected++
					}
					if int(offered.Load()) != expected {
						t.Fatalf("stage %d asked %d times, expected %d; err=%v result=%+v calls=%v", i, offered.Load()-int32(i), expected-i, err, result.Execution, model.calls())
					}
					if err != nil && !(mode == "parent_denied" && i == 1) {
						t.Fatalf("stage %d resume: %+v err=%v calls=%v", i, result.Execution, err, model.calls())
					}
				}
				rejectBad(sess.ID, req)
			}
			if mode == "approve" {
				b, err := os.ReadFile(path)
				if err != nil || string(b) != "LEAF_PRIVATE_VALUE" {
					t.Fatalf("approved write: %q %v", b, err)
				}
			} else {
				absent()
			}
			if mode == "parent_denied" {
				if calls := model.calls(); len(calls) < 3 || !slices.Equal(calls[:3], []string{"leadmodel", "scout", "writer"}) {
					t.Fatalf("failed to reach denied writer %v", calls)
				}
				if state, e := c.Execution(ctx, sess.ID, active); e != nil || state.Resumable || state.Status != harness.ExecutionCompleted && state.Status != harness.ExecutionFailed {
					t.Fatalf("forged write left an approval: %+v %v", state, e)
				}
				rs, err := c.ListToolReceipts(ctx, sess.ID)
				if err != nil {
					t.Fatal(err)
				}
				for _, r := range rs {
					if r.ToolName == "write_file" && r.State != harness.ReceiptNotExecuted {
						t.Fatalf("forged write was dispatched: %+v", r)
					}
				}
				return
			}
			if mode != "cancel" && (result.Execution == nil || result.Execution.RunID != active || result.Execution.Status != harness.ExecutionCompleted || result.Execution.Resumable || result.Execution.Attempt != 4) {
				t.Fatalf("incorrect completion: %+v err=%v", result.Execution, err)
			}
			reopen()
			rejectBad(sess.ID, last)
			checkNestedApprovalOutcome(t, ctx, c, sess.ID, active, model)
		})
	}
}

func stopNestedRole(t *testing.T, ctx context.Context, c *Client, id string, old harness.ResumeExecutionRequest, role string) harness.ResumeExecutionRequest {
	t.Helper()
	tree, err := c.TaskTree(ctx, id, harness.TaskTreeQuery{RootID: old.RunID, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range tree.Nodes {
		if n.Role != role || n.Mode != "foreground" {
			continue
		}
		stopped, err := c.CancelTaskTree(ctx, id, harness.TaskTreeCancelRequest{RootID: old.RunID, NodeID: n.ID, ExpectedVersion: n.Version})
		ref := stopped.Execution
		if err != nil || ref == nil || !ref.Resumable || ref.RunID != old.RunID || ref.Version <= old.ExpectedVersion {
			t.Fatalf("missing fenced parent continuation after stopping %s: %+v err=%v", role, ref, err)
		}
		return harness.ResumeExecutionRequest{RunID: ref.RunID, ExpectedVersion: ref.Version}
	}
	t.Fatalf("paused %s missing from task tree", role)
	return harness.ResumeExecutionRequest{}
}

func checkNestedApprovalOutcome(t *testing.T, ctx context.Context, c *Client, sessionID, runID string, model *nestedApprovalProvider) {
	t.Helper()
	mode, calls := model.mode, model.calls()
	expected := []string{"leadmodel", "scout", "writer", "writer", "scout", "leadmodel"}
	if mode == "cancel" {
		expected = expected[:3]
	} else if mode == "cancel_writer" {
		expected = []string{"leadmodel", "scout", "writer", "scout", "leadmodel"}
	} else if mode == "cancel_scout" {
		expected = []string{"leadmodel", "scout", "writer", "leadmodel"}
	}
	if !slices.Equal(calls, expected) {
		t.Fatalf("dispatch order %v, want %v", calls, expected)
	}
	snap, err := c.budgets.Snapshot(ctx, runID)
	if err != nil || snap.ModelCalls != len(expected) || snap.ToolCalls != 3 || snap.SpentTokens != int64(len(expected)*120) || snap.HeldTokens != 0 {
		t.Fatalf("shared budget: %+v err=%v", snap, err)
	}
	rs, err := c.ListToolReceipts(ctx, sessionID)
	if err != nil || len(rs) != 3 {
		t.Fatalf("receipts=%+v err=%v", rs, err)
	}
	found := map[string]bool{}
	for _, r := range rs {
		i := slices.IndexFunc(nestedApprovalCalls, func(call nestedApprovalCall) bool { return call.id == r.ToolCallID })
		if i < 0 || found[r.ToolCallID] || r.Attempt != 1 || r.SessionID != sessionID || r.RunID != runID || r.ToolName != nestedApprovalCalls[i].name || r.ArgumentsDigest == "" {
			t.Fatalf("misbound or duplicate receipt: %+v", r)
		}
		found[r.ToolCallID] = true
		if i == 2 {
			want := harness.ReceiptNotExecuted
			if mode == "approve" {
				want = harness.ReceiptCompleted
			}
			if r.State != want {
				t.Fatalf("writer receipt=%s want=%s", r.State, want)
			}
		} else if mode == "cancel" || mode == "cancel_scout" && i == 1 {
			if r.State != harness.ReceiptFailed || r.FailureCode != "cancelled" {
				t.Fatalf("cancelled parent receipt: %+v", r)
			}
		} else if r.State != harness.ReceiptCompleted {
			t.Fatalf("unsettled parent receipt: %+v", r)
		}
	}
	if mode != "cancel" {
		tree, err := c.TaskTree(ctx, sessionID, harness.TaskTreeQuery{RootID: runID, Limit: 10})
		if err != nil || len(tree.Nodes) != 3 {
			t.Fatalf("role tree=%v err=%v", tree.Nodes, err)
		}
		nodes := map[int]harness.TaskTreeNode{}
		for _, n := range tree.Nodes {
			nodes[n.Depth] = n
		}
		for depth := 1; depth <= 2; depth++ {
			n := nodes[depth]
			role := nestedApprovalCalls[depth].model
			if n.ParentID != nodes[depth-1].ID || n.Role != role || n.RootID != runID || n.Mode != "foreground" {
				t.Fatalf("wrong role binding at depth %d: %+v", depth, n)
			}
			if depth == 2 && mode == "cancel_writer" || mode == "cancel_scout" {
				if n.Status != "cancelled" {
					t.Fatalf("role survived cancellation: %+v", n)
				}
				continue
			}
			if n.Status != "completed" || n.Result == nil || n.Result.Text != model.summary(role) {
				t.Fatalf("wrong role or result at depth %d: %+v", depth, n)
			}
		}
	}
	page, err := c.HistoryPage(ctx, sessionID, "", 100)
	if err != nil {
		t.Fatal(err)
	}
	var inputs, starts, executes int
	for _, ev := range page.Events {
		if ev.Kind == "user_message" {
			inputs++
		}
		if ev.ToolCallID != "write-once" {
			continue
		}
		switch ev.Kind {
		case "tool_start":
			starts++
		case "tool_execute":
			executes++
		}
	}
	want := 0
	if mode == "approve" {
		want = 1
	}
	if inputs != 1 || starts != 1 || executes != want {
		t.Fatalf("history: root inputs=%d write starts=%d executes=%d", inputs, starts, executes)
	}
}

// Both siblings request independent writes in the same parent turn. One
// completes while the other waits again. Reopening must not replay the first
// branch or turn its pending acknowledgement into an extra tool response.
func TestSDKADKSiblingApprovalReopen(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	var mu sync.Mutex
	counts := map[string]int{}
	modelCalls := func() map[string]int { mu.Lock(); defer mu.Unlock(); return maps.Clone(counts) }
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Model    string
			Stream   bool
			Messages []struct {
				Role    string
				Content json.RawMessage
				ID      string                `json:"tool_call_id"`
				Calls   []struct{ ID string } `json:"tool_calls"`
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			t.Error(err)
			http.Error(w, "fixture", 400)
			return
		}
		mu.Lock()
		counts[q.Model]++
		round := counts[q.Model]
		mu.Unlock()
		results := map[string]string{}
		var ids []string
		for _, m := range q.Messages {
			for _, fc := range m.Calls {
				ids = append(ids, fc.ID)
			}
			if m.Role != "tool" {
				continue
			}
			if _, dup := results[m.ID]; dup {
				t.Errorf("duplicate %s result %s", q.Model, m.ID)
			}
			results[m.ID] = string(m.Content)
		}
		if q.Model == "leadmodel" && round == 1 {
			if len(results)+len(ids) != 0 {
				t.Error("unexpected tool history")
			}
			tasks := []any{}
			for i, name := range []string{"left", "right"} {
				args := fmt.Sprintf(`{"subagent_type":"%s","prompt":"job-%s"}`, name, name)
				tasks = append(tasks, map[string]any{"id": "task-" + name, "index": i, "type": "function", "function": map[string]string{"name": "task", "arguments": args}})
			}
			message := map[string]any{"role": "assistant", "tool_calls": tasks}
			choice := map[string]any{"index": 0, "finish_reason": "tool_calls", "message": message}
			if q.Stream {
				delete(choice, "message")
				choice["delta"] = message
			}
			data, _ := json.Marshal(map[string]any{"id": "parallel", "choices": []any{choice}, "usage": map[string]int{"prompt_tokens": 100, "completion_tokens": 20, "total_tokens": 120}})
			if q.Stream {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", data)
			} else {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(data)
			}
			return
		}
		raw, _ := json.Marshal(q.Messages)
		history := string(raw)
		if q.Model == "leadmodel" {
			slices.Sort(ids)
			if round != 2 || !slices.Equal(ids, []string{"task-left", "task-right"}) || len(results) != 2 || !strings.Contains(results["task-left"], "done-left") || !strings.Contains(results["task-right"], "done-right") || strings.Contains(history, "PRIVATE_") {
				t.Errorf("parent resume %d: calls=%v results=%v", round, ids, results)
			}
			skillToolResponse(w, q.Stream, "", "", "all-done")
			return
		}
		limit, other := 1, "right"
		if q.Model == "right" {
			limit, other = 2, "left"
		} else if q.Model != "left" {
			t.Error("unexpected child")
			http.Error(w, "unknown", 400)
			return
		}
		if strings.Contains(history, "job-"+other) || strings.Contains(history, "PRIVATE_"+other) || !strings.Contains(history, "job-"+q.Model) || len(ids) != round-1 || len(results) != round-1 || round > limit+1 {
			t.Errorf("%s round %d delivered wrong conversation calls=%v results=%v", q.Model, round, ids, results)
		}
		for i, id := range ids {
			if id != fmt.Sprintf("%s-%d", q.Model, i+1) || results[id] == "" {
				t.Errorf("unpaired sibling call %s", id)
			}
		}
		if round <= limit {
			id := fmt.Sprintf("%s-%d", q.Model, round)
			args := fmt.Sprintf(`{"path":"%s.txt","content":"PRIVATE_%s"}`, id, id)
			skillToolResponse(w, q.Stream, "write_file", args, "", id)
			return
		}
		skillToolResponse(w, q.Stream, "", "", "done-"+q.Model)
	}))
	defer server.Close()
	concurrency, depth, tasks := 2, 1, 2
	cfg := Config{
		NewSessionEngine: EngineADK, PermissionMode: harness.PermissionModeAsk, DataDir: t.TempDir(),
		Provider: "openai", Model: "leadmodel", BaseURL: server.URL + "/v1", APIKey: "fixture",
		ModelRoutes: map[string]harness.ModelRoute{}, ModelOutputLimits: fixtureModelOutputLimits(128, "leadmodel", "left", "right"),
		Budget:    &harness.BudgetLimits{MaxModelCalls: 7, MaxToolCalls: 5, MaxTokens: 100000},
		Subagents: &harness.SubagentsConfig{MaxConcurrent: &concurrency, MaxDepth: &depth, MaxTasksPerRoot: &tasks, CustomAgents: map[string]harness.AgentConfig{}},
	}
	for _, name := range []string{"left", "right"} {
		cfg.Subagents.CustomAgents[name] = harness.AgentConfig{Model: name, Description: "scoped writer", SystemPrompt: "PRIVATE_" + name, Tools: []string{"write_file"}}
		cfg.ModelRoutes[name] = harness.ModelRoute{Provider: "openai", Model: name, APIKey: "fixture", BaseURL: cfg.BaseURL}
	}
	c := openEngineTest(t, cfg)
	defer func() { _ = c.Close() }()
	workspace := t.TempDir()
	sess, err := c.NewSession(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	grants := map[string]int{}
	authorize := func(ids ...string) harness.PermissionHandler {
		return func(_ context.Context, p harness.PermissionRequest) (harness.PermissionDecision, error) {
			if !slices.Contains(ids, p.ToolCallID) {
				return harness.PermissionCancelled, nil
			}
			if !p.TrustedBuiltin || p.SessionID != sess.ID || grants[p.ToolCallID] != 0 || (p.ToolName != "task" && (p.ToolName != "write_file" || !p.RequiresHuman || !p.OnceOnly || !strings.Contains(string(p.Arguments), "PRIVATE_"+p.ToolCallID))) {
				t.Errorf("misdirected approval %s/%s", p.ToolName, p.ToolCallID)
				return harness.RejectOnce, harness.ErrPermissionDenied
			}
			grants[p.ToolCallID]++
			return harness.AllowOnce, nil
		}
	}
	checkFiles := func(expected ...string) {
		t.Helper()
		for _, id := range []string{"left-1", "right-1", "right-2"} {
			b, err := os.ReadFile(filepath.Join(workspace, id+".txt"))
			if slices.Contains(expected, id) {
				if err != nil || string(b) != "PRIVATE_"+id {
					t.Fatalf("%s content=%q err=%v", id, b, err)
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("premature effect %s", id)
			}
		}
	}
	result, err := c.Run(ctx, sess.ID, []harness.Content{{Type: "text", Text: "delegate two jobs"}}, nil, authorize("task-left", "task-right"))
	if err != nil || result.Execution == nil {
		t.Fatalf("initial: %+v err=%v", result.Execution, err)
	}
	root := result.Execution.RunID
	resume := func(ids ...string) {
		t.Helper()
		state := result.Execution
		if state == nil || state.Status != harness.ExecutionWaitingInput || !state.Resumable || state.RunID != root || len(state.WaitingInputs) != len(ids) {
			t.Fatalf("missing pending %v state=%+v calls=%v", ids, state, modelCalls())
		}
		for _, item := range state.WaitingInputs {
			if !slices.Contains(ids, item.ToolCallID) || item.ToolName != "write_file" {
				t.Fatalf("unexpected pending: %+v", item)
			}
		}
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
		c = openEngineTest(t, cfg)
		if _, err := c.LoadSession(ctx, sess.ID, workspace, false, nil); err != nil {
			t.Fatal(err)
		}
		req := harness.ResumeExecutionRequest{RunID: root, ExpectedVersion: state.Version}
		result, err = c.ResumeExecution(ctx, sess.ID, req, nil, authorize(ids...))
		if err != nil {
			t.Fatalf("resume %v: %+v err=%v calls=%v", ids, result.Execution, err, modelCalls())
		}
		if _, err = c.ResumeExecution(ctx, sess.ID, req, nil, authorize(ids...)); !errors.Is(err, harness.ErrExecutionConflict) {
			t.Fatalf("stale sibling resume=%v", err)
		}
	}
	checkFiles()
	resume("left-1", "right-1")
	checkFiles("left-1", "right-1")
	if got := modelCalls(); !maps.Equal(got, map[string]int{"leadmodel": 1, "left": 2, "right": 2}) {
		t.Fatalf("premature sibling completion: %v", got)
	}
	resume("right-2")
	checkFiles("left-1", "right-1", "right-2")
	if result.Execution == nil || result.Execution.Status != harness.ExecutionCompleted || result.Execution.RunID != root || len(grants) != 5 || !maps.Equal(modelCalls(), map[string]int{"leadmodel": 2, "left": 2, "right": 3}) {
		t.Fatalf("incomplete sibling run %+v grants=%v calls=%v", result.Execution, grants, modelCalls())
	}
	bill, err := c.budgets.Snapshot(ctx, root)
	if err != nil || bill.ModelCalls != 7 || bill.ToolCalls != 5 || bill.SpentTokens != 840 || bill.HeldTokens != 0 {
		t.Fatalf("budget=%+v err=%v", bill, err)
	}
	receipts, err := c.ListToolReceipts(ctx, sess.ID)
	if err != nil || len(receipts) != 5 {
		t.Fatalf("receipts=%v err=%v", receipts, err)
	}
	for _, r := range receipts {
		if r.State != harness.ReceiptCompleted || r.RunID != root || r.Attempt != 1 || grants[r.ToolCallID] != 1 {
			t.Fatalf("unsettled sibling receipt: %+v", r)
		}
	}
}
