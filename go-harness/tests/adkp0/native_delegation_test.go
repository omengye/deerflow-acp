//go:build adk_native_probe

package adkp0

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"iter"
	"slices"
	"sync/atomic"
	"testing"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/adk/v2/tool/toolconfirmation"
	"google.golang.org/genai"
)

// Run from go-harness with
//
//	go test -tags adk_native_probe -count=1 -v -run '^TestNativeTaskDelegation$' ./tests/adkp0
//
// Both depths must meet the same contract. The probe deliberately fails if
// upstream cannot dispatch or resume a nested task. No host plugins are used.
func TestNativeTaskDelegation(t *testing.T) {
	for _, depth := range []int{1, 2} {
		t.Run(fmt.Sprintf("depth_%d", depth), func(t *testing.T) {
			svc := session.InMemoryService()
			if _, err := svc.Create(t.Context(), &session.CreateRequest{AppName: "app", UserID: "u", SessionID: "s"}); err != nil {
				t.Fatal(err)
			}
			var effects atomic.Int32
			var invocation, pending string
			var closed []string
			defer func() {
				t.Logf("invocation=%s confirmation=%s effects=%d returns=%v", invocation, pending, effects.Load(), closed)
			}()
			run := func(msg *genai.Content) {
				t.Helper()
				// Rebuild the runner, model, agents and tool on every delivery.
				// ADK resolves the original invocation from the confirmation ID.
				r := delegationRunner(t, svc, depth, &effects)
				for ev, err := range r.Run(t.Context(), "u", "s", msg, agent.RunConfig{MaxLLMCalls: 8}) {
					if err != nil {
						t.Fatalf("GAP: native delegation: %v", err)
					}
					if ev.ErrorCode != "" {
						t.Fatalf("GAP: %s: %s", ev.ErrorCode, ev.ErrorMessage)
					}
					if invocation == "" {
						invocation = ev.InvocationID
					}
					if invocation == "" || ev.InvocationID != invocation {
						t.Fatalf("invocation changed from %q to %q", invocation, ev.InvocationID)
					}
					for fc := range ev.FunctionCalls() {
						t.Logf("%s calls %s in scope %q", ev.Author, fc.Name, ev.IsolationScope)
						if fc.Name == toolconfirmation.FunctionCallName {
							if pending != "" || ev.Author != "leaf" || !slices.Contains(ev.LongRunningToolIDs, fc.ID) {
								t.Fatal("unexpected confirmation")
							}
							pending = fc.ID
						}
					}
					for fr := range ev.FunctionResponses() {
						switch fr.Name {
						case "finish_task":
							if fr.Response["result"] != "Task completed." {
								t.Fatalf("finish_task failed: %v", fr.Response)
							}
							closed = append(closed, "finish-"+ev.Author)
						case "leaf", "middle":
							if len(fr.Response) != 1 || fr.Response["done"] != true {
								t.Fatalf("unexpected %s output: %v", fr.Name, fr.Response)
							}
							closed = append(closed, "return-"+fr.Name)
						}
					}
					if ev.Author == "root" && ev.IsFinalResponse() && ev.Content != nil && len(ev.Content.Parts) == 1 && ev.Content.Parts[0].Text == "completed" {
						closed = append(closed, "root")
					}
				}
			}
			run(genai.NewContentFromText("perform action", genai.RoleUser))
			if pending == "" || effects.Load() != 0 || len(closed) != 0 {
				t.Fatal("GAP: expected an unresolved delegation paused before the leaf effect")
			}
			reply := genai.NewContentFromFunctionResponse(toolconfirmation.FunctionCallName, map[string]any{"confirmed": true}, genai.RoleUser)
			reply.Parts[0].FunctionResponse.ID = pending
			run(reply)
			want := []string{"finish-leaf", "return-leaf"}
			if depth == 2 {
				want = append(want, "finish-middle", "return-middle")
			}
			if effects.Load() != 1 || !slices.Equal(closed, append(want, "root")) {
				t.Fatal("GAP: expected one effect and an ordered return to the root")
			}
		})
	}
}

func delegationRunner(t *testing.T, svc session.Service, depth int, effects *atomic.Int32) *runner.Runner {
	t.Helper()
	type input struct {
		Value string `json:"value"`
	}
	fn, err := functiontool.New(functiontool.Config{Name: "effect", RequireConfirmation: true},
		func(_ agent.Context, arg input) (map[string]any, error) {
			if arg.Value != "LEAF_PRIVATE_INPUT" {
				return nil, fmt.Errorf("lost original leaf argument")
			}
			effects.Add(1)
			return map[string]any{"result": "LEAF_PRIVATE_RESULT"}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	build := func(cfg llmagent.Config) agent.Agent {
		cfg.Description = cfg.Name
		if cfg.Mode == llmagent.ModeTask {
			cfg.OutputSchema = &genai.Schema{Type: genai.TypeObject, Properties: map[string]*genai.Schema{"done": {Type: genai.TypeBoolean}}, Required: []string{"done"}}
		}
		a, err := llmagent.New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	child := build(llmagent.Config{Name: "leaf", Mode: llmagent.ModeTask, Model: delegationModel{"leaf", "effect"}, Tools: []tool.Tool{fn}})
	if depth == 2 {
		child = build(llmagent.Config{Name: "middle", Mode: llmagent.ModeTask, Model: delegationModel{"middle", "leaf"}, SubAgents: []agent.Agent{child}})
	}
	root := build(llmagent.Config{Name: "root", Mode: llmagent.ModeChat, Model: delegationModel{"root", child.Name()}, SubAgents: []agent.Agent{child}})
	r, err := runner.New(runner.Config{AppName: "app", Agent: root, SessionService: svc})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// The script only advances on the corresponding tool result in model history.
type delegationModel struct{ role, next string }

func (m delegationModel) Name() string                     { return "local" }
func (m delegationModel) Capabilities() model.Capabilities { return model.Capabilities{} }
func (m delegationModel) GenerateContent(_ context.Context, req *model.LLMRequest, _ bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		raw, err := json.Marshal(req)
		if err != nil {
			yield(nil, err)
			return
		}
		if m.role != "leaf" && bytes.Contains(raw, []byte("LEAF_PRIVATE_")) {
			yield(nil, fmt.Errorf("leaf data leaked to %s", m.role))
			return
		}
		done := false
		for _, c := range req.Contents {
			for _, p := range c.Parts {
				if fr := p.FunctionResponse; fr != nil && fr.Name == m.next {
					done = fr.Response["done"] == true || m.role == "leaf" && fr.Response["result"] == "LEAF_PRIVATE_RESULT"
				}
			}
		}
		out := genai.NewContentFromText("completed", genai.RoleModel)
		if !done || m.role != "root" {
			name, args := m.next, map[string]any{"request": "perform action"}
			if done {
				name, args = "finish_task", map[string]any{"done": true}
			} else if m.role == "leaf" {
				args = map[string]any{"value": "LEAF_PRIVATE_INPUT"}
			}
			if req.Tools[name] == nil {
				yield(nil, fmt.Errorf("%s was not offered %s", m.role, name))
				return
			}
			out.Parts[0] = &genai.Part{FunctionCall: &genai.FunctionCall{ID: rand.Text(), Name: name, Args: args}}
		}
		yield(&model.LLMResponse{Content: out}, nil)
	}
}
