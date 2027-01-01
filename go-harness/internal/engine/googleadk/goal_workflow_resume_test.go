package googleadk

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"iter"
	"path/filepath"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/continuation"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/guard"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/sessiondb"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
	hr "github.com/omengye/deerflow-acp/go-harness/internal/runtime"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/plugin"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/adk/v2/tool/toolconfirmation"
	"google.golang.org/genai"
	_ "modernc.org/sqlite"
)

type goalResumeModel struct {
	calls  int
	resume bool
	tool   string
}

func (*goalResumeModel) Name() string                     { return "resume" }
func (*goalResumeModel) Capabilities() model.Capabilities { return model.Capabilities{} }
func (m *goalResumeModel) GenerateContent(_ context.Context, req *model.LLMRequest, _ bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		m.calls++
		var c *genai.Content
		switch {
		case m.resume && m.calls == 1:
			ok, instruction := false, false
			for _, content := range req.Contents {
				for _, p := range content.Parts {
					if strings.Contains(p.Text, "[goal_judge] said: continue") {
						instruction = true
					}
					if f := p.FunctionResponse; f != nil && f.ID == "call" && f.Name == m.tool && f.Response["status"] == "ready" {
						ok = true
					}
				}
			}
			if !ok || !instruction {
				yield(nil, errors.New("approved result missing from prompt"))
				return
			}
			c = genai.NewContentFromText("second", genai.RoleModel)
		case !m.resume && m.calls == 1:
			c = genai.NewContentFromText("first", genai.RoleModel)
		case !m.resume && m.calls == 2:
			c = genai.NewContentFromFunctionCall(m.tool, map[string]any{}, genai.RoleModel)
			c.Parts[0].FunctionCall.ID = "call"
		default:
			yield(nil, errors.New("unexpected model replay"))
			return
		}
		yield(&model.LLMResponse{Content: c, FinishReason: genai.FinishReasonStop, TurnComplete: true, UsageMetadata: &genai.GenerateContentResponseUsageMetadata{PromptTokenCount: 8, CandidatesTokenCount: 2, TotalTokenCount: 10}}, nil)
	}
}

// Rebuild the host, ledger, native SQLite session, agent and runner at
// the checkpoint. A continuation must not repeat the interrupted tool.
func TestGoalWorkflowResume(t *testing.T) {
	for _, name := range []string{"apply", "task_wait"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "fixture.db")
			effects := 0
			phase := func(resume bool) {
				t.Helper()
				db, err := sql.Open("sqlite", path)
				if err != nil {
					t.Fatal(err)
				}
				db.SetMaxOpenConns(1)
				defer db.Close()
				svc, err := sessiondb.New(db)
				if err != nil {
					t.Fatal(err)
				}
				store, err := hr.NewStore(ctx, db)
				if err != nil {
					t.Fatal(err)
				}
				if !resume {
					if err = store.SetDefaultEngine(hr.EngineADK); err != nil {
						t.Fatal(err)
					}
					x, err := store.CreateSession(ctx, t.TempDir(), "local")
					if err != nil {
						t.Fatal(err)
					}
					if err = store.BeginRun(ctx, harness.RunRequest{Session: x, RunID: "run", InputID: "input"}); err != nil {
						t.Fatal(err)
					}
				}
				b, err := store.RunEngine(ctx, "run")
				if err != nil {
					t.Fatal(err)
				}
				x, err := store.Session(ctx, b.NativeSessionID)
				if err != nil {
					t.Fatal(err)
				}
				ledger, err := budget.New(db, budget.Config{})
				if err != nil {
					t.Fatal(err)
				}
				scope := budget.Scope{RootBudgetID: "run", MemberID: "run", SessionID: x.ID, AttemptID: fmt.Sprint("attempt-", resume), Fence: 1}
				if resume {
					scope.Fence = 2
				} else if err = ledger.CreateRoot(ctx, budget.RootSpec{RootBudgetID: "run", RootRunID: "run", SessionID: x.ID, Limits: harness.BudgetLimits{MaxModelCalls: 3, MaxToolCalls: 1, MaxTokens: 100000}}); err != nil {
					t.Fatal(err)
				}
				if err = ledger.BeginAttempt(ctx, scope); err != nil {
					t.Fatal(err)
				}
				g, err := guard.New(guard.Config{
					AppName: b.AppName, UserID: b.UserID, NativeSessionID: b.NativeSessionID, SessionID: x.ID, RunID: "run", ConfigVersion: x.ConfigVersion, Receipts: store, Sessions: svc,
					Scope: scope, Ledger: ledger, Estimate: func(*model.LLMRequest) (int64, int, error) { return 32, 32, nil },
					Emit: func(c context.Context, e harness.RunEvent) error { _, err := store.Append(c, e); return err },
					Authorize: func(_ context.Context, p harness.PermissionRequest) (harness.PermissionDecision, error) {
						if p.ToolName != name || p.ToolCallID != "call" {
							return "", harness.ErrPermissionDenied
						}
						if name == "apply" && !resume {
							return "", tool.ErrConfirmationRequired
						}
						return harness.AllowOnce, nil
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				fn, err := functiontool.New(functiontool.Config{Name: name, IsLongRunning: name == "task_wait"}, func(c agent.Context, _ struct{}) (map[string]any, error) {
					if _, err := g.Claim(c, name); err != nil {
						return nil, err
					}
					if name == "apply" && (c.ToolConfirmation() == nil || !c.ToolConfirmation().Confirmed) {
						return nil, harness.ErrPermissionDenied
					}
					effects++
					if name == "task_wait" {
						if err := g.KeepTaskWait(interaction.TaskWait{SessionID: x.ID, RunID: "run", RootBudgetID: "run", CallID: c.FunctionCallID(), TaskID: "task", AfterVersion: 1}); err != nil {
							return nil, err
						}
						c.Actions().SkipSummarization = true
						return map[string]any{"status": "pending"}, nil
					}
					return map[string]any{"status": "ready"}, nil
				})
				if err != nil {
					t.Fatal(err)
				}
				modelStub := &goalResumeModel{tool: name, resume: resume}
				evaluations := 0
				cfg := agent.RunConfig{StreamingMode: agent.StreamingModeSSE, MaxLLMCalls: 3}
				var invocation string
				var reply *genai.Content
				if resume {
					saved, err := svc.Get(ctx, &session.GetRequest{AppName: b.AppName, UserID: b.UserID, SessionID: b.NativeSessionID})
					if err != nil {
						t.Fatal(err)
					}
					for e := range saved.Session.Events().All() {
						if e.Author == "goal_judge" {
							evaluations++
						}
						for fc := range e.FunctionCalls() {
							if fc.Name == toolconfirmation.FunctionCallName || (fc.Name == "task_wait" && fc.ID == "call") {
								invocation = e.InvocationID
								payload := map[string]any{"confirmed": true}
								if name == "task_wait" {
									payload = map[string]any{"status": "ready"}
								}
								reply = genai.NewContentFromFunctionResponse(fc.Name, payload, genai.RoleUser)
								reply.Parts[0].FunctionResponse.ID = fc.ID
							}
						}
					}
					if invocation == "" || reply == nil || evaluations != 1 {
						t.Fatalf("missing persisted prompt, evaluations=%d", evaluations)
					}
				}
				root := newGoalFixture(t, llmagent.Config{Name: "lead", Model: modelStub, Tools: []tool.Tool{fn}}, &evaluations, func(c agent.Context, answer string) error {
					if resume && (answer != "second" || c.InvocationID() != invocation) || !resume && answer != "first" {
						return fmt.Errorf("stale evaluation %q", answer)
					}
					return nil
				})
				rc := runner.Config{AppName: b.AppName, Agent: root, SessionService: svc}
				rc.PluginConfig.Plugins = []*plugin.Plugin{g.Plugin()}
				r, err := continuation.New(rc)
				if err != nil {
					t.Fatal(err)
				}
				stream := r.Run(ctx, b.UserID, b.NativeSessionID, genai.NewContentFromText("start", genai.RoleUser), cfg)
				if resume {
					stream = r.Resume(ctx, b.UserID, b.NativeSessionID, invocation, reply, cfg)
				}
				for _, runErr := range stream {
					if runErr != nil {
						t.Fatalf("resume=%t err=%v guard=%v", resume, runErr, g.Err())
					}
				}
				if g.Err() != nil {
					t.Fatal(g.Err())
				}
				outcome := budget.OutcomeWaitingInput
				if resume {
					outcome = budget.OutcomeCompleted

					saved, err := svc.Get(ctx, &session.GetRequest{AppName: b.AppName, UserID: b.UserID, SessionID: b.NativeSessionID})
					if err != nil {
						t.Fatal(err)
					}
					if err = store.Finish(ctx, "run", "end_turn", nil); err != nil {
						t.Fatal(err)
					}
					var seq int
					var boundaryID string
					if err = db.QueryRowContext(ctx, "SELECT native_sequence,event_id FROM harness_conversation_turns WHERE session_id=? AND run_id='run'", x.ID).Scan(&seq, &boundaryID); err != nil {
						for e := range saved.Session.Events().All() {
							t.Logf("author=%s content=%t node=%+v meta=%v", e.Author, e.Content != nil, e.NodeInfo, e.CustomMetadata)
						}
						t.Fatal(err)
					}
					tail := saved.Session.Events().At(seq - 1)
					if tail.ID != boundaryID || tail.Content == nil || tail.Content.Role != genai.RoleModel || tail.Content.Parts[0].Text != "second" || tail.Author != "lead" || tail.InvocationID != invocation || !tail.IsFinalResponse() {
						t.Fatalf("unexpected conversation boundary author=%q content=%v node=%+v meta=%v", tail.Author, tail.Content, tail.NodeInfo, tail.CustomMetadata)
					}
					duplicate := false
					for _, replayErr := range r.Resume(ctx, b.UserID, b.NativeSessionID, invocation, reply, cfg) {
						if replayErr != nil {
							duplicate = true
							break
						}
						t.Fatal("duplicate delivery reached runner")
					}
					if !duplicate {
						t.Fatal("missing duplicate rejection")
					}

				}
				if err = ledger.EndAttempt(ctx, scope, outcome); err != nil {
					t.Fatal(err)
				}
				snap, err := ledger.Snapshot(ctx, "run")
				if err != nil {
					t.Fatal(err)
				}
				if !resume {
					if modelStub.calls != 2 || evaluations != 1 || effects != map[string]int{"apply": 0, "task_wait": 1}[name] || snap.ModelCalls != 2 || snap.ToolCalls != 1 {
						t.Fatalf("before resume calls=%d eval=%d effects=%d budget=%+v", modelStub.calls, evaluations, effects, snap)
					}
				} else if modelStub.calls != 1 || evaluations != 2 || effects != 1 || snap.ModelCalls != 3 || snap.ToolCalls != 1 || snap.HeldTokens != 0 || snap.SpentTokens != 30 {
					t.Fatalf("after resume calls=%d eval=%d effects=%d budget=%+v", modelStub.calls, evaluations, effects, snap)
				}
			}
			phase(false)
			phase(true)
		})
	}
}
