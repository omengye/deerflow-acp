package hosttools

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"iter"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/agents"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/continuation"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/guard"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/sessiondb"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/plugin"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/toolconfirmation"
	"google.golang.org/genai"
)

type taskModel struct {
	script
	replies  []map[string]any
	called   []string
	answered []string
}

func (m *taskModel) GenerateContent(ctx context.Context, r *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	for _, c := range r.Contents {
		for _, p := range c.Parts {
			if fc := p.FunctionCall; fc != nil && fc.Name == "task" {
				m.called = append(m.called, fc.ID)
			}
			if fr := p.FunctionResponse; fr != nil && fr.Name == "task" {
				m.replies = append(m.replies, fr.Response)
				m.answered = append(m.answered, fr.ID)
			}
		}
	}
	return m.script.GenerateContent(ctx, r, stream)
}

func TestDurableTaskRunner(t *testing.T) {
	for _, tc := range []struct {
		name             string
		ask, pause, deny bool
	}{
		{"inline", false, false, false}, {"approved_inline", true, false, false}, {"rejected", true, false, true}, {"suspended", false, true, false}, {"approved_suspended", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db, err := sqlite.Open(filepath.Join(t.TempDir(), "ledger.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			ledger, err := budget.New(db.DB(), budget.Config{})
			if err != nil {
				t.Fatal(err)
			}
			if err = ledger.CreateRoot(ctx, budget.RootSpec{RootBudgetID: "root", RootRunID: "run", SessionID: "session", Limits: harness.DefaultBudgetLimits()}); err != nil {
				t.Fatal(err)
			}
			req := harness.RunRequest{Session: harness.Session{ID: "session"}, RunID: "run", RootBudgetID: "root"}
			m := &taskModel{script: script{rounds: [][]*genai.Part{{callPart("child", "task", map[string]any{"subagent_type": "worker", "prompt": "test"})}}}}
			var receipt harness.ToolReceipt
			var events []string
			var attempts int64
			var invocation, confirmation, operation string
			var children int
			var active budget.Scope
			var s *Set
			var r *continuation.Runner
			setup := func() {
				t.Helper()
				attempts++
				svc, err := sessiondb.New(db.DB())
				if err != nil {
					t.Fatal(err)
				}
				if attempts == 1 {
					if _, err = svc.Create(ctx, &session.CreateRequest{AppName: "app", UserID: "user", SessionID: "native"}); err != nil {
						t.Fatal(err)
					}
				}
				active = budget.Scope{RootBudgetID: "root", SessionID: "session", MemberID: "run", AttemptID: fmt.Sprintf("attempt-%d", attempts), Fence: attempts}
				if err = ledger.BeginAttempt(ctx, active); err != nil {
					t.Fatal(err)
				}
				s, err = New(ctx, Config{Request: req, PermissionMode: harness.PermissionModeAsk, Permission: func(_ context.Context, p harness.PermissionRequest) (harness.PermissionDecision, error) {
					if p.ToolCallID != "child" || !p.TrustedBuiltin || p.ToolName != "task" {
						return "", harness.ErrPermissionDenied
					}
					if tc.ask && attempts == 1 {
						return "", tool.ErrConfirmationRequired
					}
					if tc.deny {
						return harness.RejectOnce, nil
					}
					return harness.AllowOnce, nil
				}})
				if err != nil {
					t.Fatal(err)
				}
				err = s.AddDurableTask(agents.Invocation{}, []string{"worker"}, func(c context.Context, id, role, prompt string) (string, error) {
					children++
					provenance, ok := interaction.PermissionProvenanceFromContext(c)
					if !ok || provenance.OperationID == "" || provenance.RootID != "root" || provenance.RoleID != "" || id != "child" || role != "worker" || prompt != "test" {
						return "", harness.ErrTaskOriginConflict
					}
					operation = provenance.OperationID
					if tc.pause {
						return "", ErrDelegationPending
					}
					return "actual summary", nil
				})
				if err != nil {
					t.Fatal(err)
				}
				g, err := guard.New(guard.Config{AppName: "app", UserID: "user", SessionID: "session", NativeSessionID: "native", RunID: "run", Sessions: svc, Receipts: receipts{receipt}, Prepare: s.Prepare, Source: s.Source, Authorize: s.Authorize, Ledger: ledger, Scope: active, Estimate: func(*model.LLMRequest) (int64, int, error) { return 10, 30, nil }, Emit: func(_ context.Context, e harness.RunEvent) error {
					if e.ToolName != "task" {
						return nil
					}
					events = append(events, e.Kind)
					switch e.Kind {
					case "tool_start":
						receipt = harness.ToolReceipt{SessionID: e.SessionID, RunID: e.RunID, ToolName: e.ToolName, ToolCallID: e.ToolCallID, State: harness.ReceiptPending, ArgumentsDigest: fmt.Sprintf("%x", sha256.Sum256(e.Arguments))}
					case "tool_execute":
						receipt.State = harness.ReceiptStarted
					case "tool_end":
						if tc.deny {
							receipt.State = harness.ReceiptNotExecuted
						} else if len(e.Content) != 1 || e.Content[0].Text != "actual summary" {
							return harness.ErrReceiptConflict
						} else {
							receipt.State = harness.ReceiptCompleted
						}
					}
					return nil
				}})
				if err != nil {
					t.Fatal(err)
				}
				s.Bind(g)
				a, err := llmagent.New(llmagent.Config{Name: "parent", Mode: llmagent.ModeChat, Model: m, Tools: s.Tools})
				if err != nil {
					t.Fatal(err)
				}
				cfg := runner.Config{AppName: "app", Agent: a, SessionService: svc}
				cfg.PluginConfig.Plugins = []*plugin.Plugin{g.Plugin()}
				r, err = continuation.New(cfg)
				if err != nil {
					t.Fatal(err)
				}
			}
			deliver := func(msg *genai.Content) error {
				var seq iter.Seq2[*session.Event, error]
				if msg == nil {
					seq = r.Run(ctx, "user", "native", genai.NewContentFromText("start", genai.RoleUser), agent.RunConfig{})
				} else {
					seq = r.Resume(ctx, "user", "native", invocation, msg, agent.RunConfig{})
				}
				for ev, err := range seq {
					if err != nil {
						return errors.Join(err, s.guard.Err())
					}
					if ev == nil || ev.Partial {
						continue
					}
					if invocation == "" {
						invocation = ev.InvocationID
					}
					if ev.InvocationID != invocation {
						return harness.ErrTaskOriginConflict
					}
					for fc := range ev.FunctionCalls() {
						if fc.Name == toolconfirmation.FunctionCallName {
							confirmation = fc.ID
						}
					}
				}
				return s.guard.Err()
			}
			setup()
			if err = deliver(nil); err != nil {
				t.Fatal(err)
			}
			if tc.ask {
				if m.calls != 1 || children != 0 || confirmation == "" || receipt.State != harness.ReceiptPending || len(s.guard.Delegations()) != 0 {
					t.Fatalf("missing initial approval: confirmation=%q events=%v model=%d children=%d", confirmation, events, m.calls, children)
				}
				if err = ledger.EndAttempt(ctx, active, budget.OutcomeWaitingInput); err != nil {
					t.Fatal(err)
				}
				setup()
				msg := genai.NewContentFromFunctionResponse(toolconfirmation.FunctionCallName, map[string]any{"confirmed": !tc.deny}, genai.RoleUser)
				msg.Parts[0].FunctionResponse.ID = confirmation
				if err = deliver(msg); err != nil {
					t.Fatal(err)
				}
			}
			if tc.pause {
				ds := s.guard.Delegations()
				if len(ds) != 1 || ds[0].OperationID != operation || !ledger.ToolStillPaused(ctx, operation) || children != 1 || m.calls != 1 || !slices.Equal(events, []string{"tool_start", "tool_execute"}) {
					t.Fatalf("suspension: ds=%v calls=%d children=%d events=%v", ds, m.calls, children, events)
				}
				if err = ledger.EndAttempt(ctx, active, budget.OutcomeWaitingInput); err != nil {
					t.Fatal(err)
				}
				setup()
				d := ds[0]
				if err = s.guard.ValidateDelegation(ctx, d); err != nil {
					t.Fatal(err)
				}
				changed := d
				changed.Handoff = !changed.Handoff
				if err = s.guard.ValidateDelegation(ctx, changed); err == nil {
					t.Fatal("modified metadata accepted")
				}
				part, err := s.ResumeDelegation(ctx, d, "actual summary")
				if err != nil {
					t.Fatal(err)
				}
				if _, err = s.ResumeDelegation(ctx, d, "forged"); err == nil {
					t.Fatal("repeated payload accepted")
				}
				msg := &genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{part}}
				if err = deliver(msg); err != nil {
					t.Fatal(err)
				}
				if err = deliver(msg); !errors.Is(err, continuation.ErrInvalidReply) {
					t.Fatalf("duplicate: %v", err)
				}
			}
			if err = ledger.EndAttempt(ctx, active, budget.OutcomeCompleted); err != nil {
				t.Fatal(err)
			}
			snap, err := ledger.Snapshot(ctx, "root")
			if err != nil || snap.ToolCalls != 1 || snap.ModelCalls != 2 || snap.HeldTokens != 0 || m.calls != 2 || len(m.replies) != 1 || len(s.guard.Delegations()) != 0 || !slices.Equal(m.called, []string{"child"}) || !slices.Equal(m.answered, m.called) {
				t.Fatalf("snapshot=%+v model=%d replies=%v events=%v err=%v", snap, m.calls, m.replies, events, err)
			}
			if tc.deny {
				if children != 0 || m.replies[0]["error"] == nil || !slices.Equal(events, []string{"tool_start", "tool_end"}) {
					t.Fatal(events, m.replies)
				}
			} else if children != 1 || m.replies[0]["result"] != "actual summary" || !slices.Equal(events, []string{"tool_start", "tool_execute", "tool_end"}) {
				t.Fatal(events, m.replies)
			}
		})
	}
}

func TestDurableTaskSiblings(t *testing.T) {
	ctx := t.Context()
	svc := session.InMemoryService()
	if _, err := svc.Create(ctx, &session.CreateRequest{AppName: "app", UserID: "user", SessionID: "session"}); err != nil {
		t.Fatal(err)
	}
	var round []*genai.Part
	for _, id := range []string{"early", "first", "last"} {
		round = append(round, callPart(id, "task", map[string]any{"prompt": id, "subagent_type": "worker"}))
	}
	m := &taskModel{script: script{rounds: [][]*genai.Part{round}}}
	var mu sync.Mutex
	var started receipts
	var finished []string
	var effects []string
	setup := func() (*Set, *continuation.Runner) {
		t.Helper()
		req := harness.RunRequest{Session: harness.Session{ID: "session"}, RunID: "run"}
		s, err := New(ctx, Config{Request: req, PermissionMode: harness.PermissionModeAsk, Permission: func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
			return harness.AllowOnce, nil
		}})
		if err != nil {
			t.Fatal(err)
		}
		err = s.AddDurableTask(agents.Invocation{}, []string{"worker"}, func(_ context.Context, id, role, prompt string) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			effects = append(effects, id)
			if id == "early" {
				return "early summary", nil
			}
			return "", ErrDelegationPending
		})
		if err != nil {
			t.Fatal(err)
		}
		g, err := guard.New(guard.Config{AppName: "app", UserID: "user", SessionID: "session", RunID: "run", Sessions: svc, Receipts: slices.Clone(started), Prepare: s.Prepare, Source: s.Source, Authorize: s.Authorize, Emit: func(_ context.Context, e harness.RunEvent) error {
			mu.Lock()
			defer mu.Unlock()
			if e.Kind == "tool_start" {
				started = append(started, harness.ToolReceipt{SessionID: e.SessionID, RunID: e.RunID, ToolName: e.ToolName, ToolCallID: e.ToolCallID, State: harness.ReceiptPending, ArgumentsDigest: fmt.Sprintf("%x", sha256.Sum256(e.Arguments))})
			} else if e.Kind == "tool_execute" {
				for i := range started {
					if started[i].ToolCallID == e.ToolCallID {
						started[i].State = harness.ReceiptStarted
					}
				}
			} else if e.Kind == "tool_end" {
				if e.Status != "completed" || len(e.Content) != 1 || e.Content[0].Text != e.ToolCallID+" summary" {
					return harness.ErrReceiptConflict
				}
				finished = append(finished, e.ToolCallID)
			}
			return nil
		}})
		if err != nil {
			t.Fatal(err)
		}
		s.Bind(g)
		a, err := llmagent.New(llmagent.Config{Name: "parent", Mode: llmagent.ModeChat, Model: m, Tools: s.Tools})
		if err != nil {
			t.Fatal(err)
		}
		cfg := runner.Config{AppName: "app", Agent: a, SessionService: svc}
		cfg.PluginConfig.Plugins = []*plugin.Plugin{g.Plugin()}
		r, err := continuation.New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		return s, r
	}
	s, r := setup()
	for _, err := range r.Run(ctx, "user", "session", genai.NewContentFromText("start", genai.RoleUser), agent.RunConfig{}) {
		if err != nil {
			t.Fatal(err)
		}
	}
	ds := s.guard.Delegations()
	if len(ds) != 2 || m.calls != 1 || !slices.Equal(finished, []string{"early"}) || len(effects) != 3 {
		t.Fatalf("suspended=%+v finished=%v effects=%v calls=%d", ds, finished, effects, m.calls)
	}
	slices.Reverse(ds)
	resume := func(parts ...*genai.Part) error {
		for _, err := range r.Resume(ctx, "user", "session", ds[0].InvocationID, &genai.Content{Role: genai.RoleUser, Parts: parts}, agent.RunConfig{}) {
			if err != nil {
				return errors.Join(err, s.guard.Err())
			}
		}
		return s.guard.Err()
	}
	for _, kind := range []string{"partial", "forged", "uncertain", "valid"} {
		s, r = setup()
		var parts []*genai.Part
		for _, d := range ds {
			part, err := s.ResumeDelegation(ctx, d, d.CallID+" summary")
			if err != nil {
				t.Fatal(err)
			}
			parts = append(parts, part)
		}
		switch kind {
		case "partial":
			if err := resume(parts[0]); !errors.Is(err, continuation.ErrInvalidReply) {
				t.Fatal(err)
			}
		case "forged":
			parts[1].FunctionResponse.Response["result"] = "not from host"
			if err := resume(parts...); !errors.Is(err, harness.ErrTaskOriginConflict) {
				t.Fatal(err)
			}
		case "uncertain":
			for i := range started {
				if started[i].ToolCallID == ds[0].CallID {
					started[i].State = harness.ReceiptUncertain
				}
			}
			s, r = setup()
			if err := s.guard.ValidateDelegation(ctx, ds[0]); !errors.Is(err, harness.ErrReconciliationRequired) {
				t.Fatal(err)
			}
			for i := range started {
				if started[i].ToolCallID == ds[0].CallID {
					started[i].State = harness.ReceiptStarted
				}
			}
		case "valid":
			if err := resume(parts...); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if len(finished) != 1 || len(effects) != 3 || m.calls != 1 {
			t.Fatalf("early effects after %s: %v %v %d", kind, effects, finished, m.calls)
		}
	}
	slices.Sort(m.called)
	slices.Sort(m.answered)
	if len(effects) != 3 || len(finished) != 3 || m.calls != 2 || !slices.Equal(m.called, []string{"early", "first", "last"}) || !slices.Equal(m.called, m.answered) {
		t.Fatalf("finished=%v calls=%v responses=%v replies=%v", finished, m.called, m.answered, m.replies)
	}
}
