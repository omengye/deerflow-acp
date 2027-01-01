package hosttools

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	legacy "github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/continuation"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/guard"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
	"github.com/omengye/deerflow-acp/go-harness/internal/toolidentity"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/plugin"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

type waitFixture struct {
	toolidentity.Native
	ready bool
	calls int
	interaction.InteractionBroker
}

func (*waitFixture) DurableTaskWait() bool { return true }
func (*waitFixture) Info(context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{Name: "task_wait"}, nil
}
func (w *waitFixture) InvokableRun(ctx context.Context, raw string, _ ...legacy.Option) (string, error) {
	id := interaction.ToolCallID(ctx, nil)
	var in struct {
		TaskID       string
		AfterVersion int64
	}
	if id != "address" || json.Unmarshal([]byte(raw), &in) != nil || in.TaskID != "child" || in.AfterVersion != 2 {
		return "", harness.ErrTaskOriginConflict
	}
	w.calls++
	if w.ready {
		return "finished", nil
	}
	return "", &interaction.PendingTaskWait{Wait: interaction.TaskWait{TaskID: in.TaskID, AfterVersion: in.AfterVersion, CallID: id, SessionID: "session", RunID: "run", RootBudgetID: "budget"}}
}

func TestWaitBindingSurvivesMixedCheckpoint(t *testing.T) {
	service := session.InMemoryService()
	if _, err := service.Create(t.Context(), &session.CreateRequest{AppName: "app", UserID: "user", SessionID: "native"}); err != nil {
		t.Fatal(err)
	}
	wait := &waitFixture{Native: toolidentity.Builtin("task_wait")}
	m := &script{rounds: [][]*genai.Part{{callPart("address", "task_wait", map[string]any{"taskId": "child", "afterVersion": 2})}}}
	req := harness.RunRequest{RunID: "run", RootBudgetID: "budget", Session: harness.Session{ID: "session"}}
	receiptsWritten := 0
	attempt := func() (*Set, *continuation.Runner) {
		s, err := New(t.Context(), Config{Request: req, Tools: []legacy.BaseTool{wait}, PermissionMode: harness.PermissionModeAuto})
		if err != nil {
			t.Fatal(err)
		}
		g, err := guard.New(guard.Config{AppName: "app", UserID: "user", SessionID: "session", NativeSessionID: "native", RunID: "run", Receipts: receipts{}, Prepare: s.Prepare, Source: s.Source, Authorize: s.Authorize,
			Emit: func(_ context.Context, e harness.RunEvent) error {
				if e.Kind == "tool_execute" {
					receiptsWritten++
				}
				return nil
			}})
		if err != nil {
			t.Fatal(err)
		}
		s.Bind(g)
		a, err := llmagent.New(llmagent.Config{Name: "worker", Model: m, Tools: s.Tools})
		if err != nil {
			t.Fatal(err)
		}
		cfg := runner.Config{AppName: "app", Agent: a, SessionService: service}
		cfg.PluginConfig.Plugins = []*plugin.Plugin{g.Plugin()}
		r, err := continuation.New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		return s, r
	}
	first, r := attempt()
	var invocation string
	for ev, err := range r.Run(t.Context(), "user", "native", genai.NewContentFromText("wait", genai.RoleUser), agent.RunConfig{}) {
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(ev.LongRunningToolIDs, "address") {
			invocation = ev.InvocationID
		}
	}
	saved := first.guard.TaskWaits()
	if first.guard.Err() != nil || invocation == "" || len(saved) != 1 || saved[0].NativeInterruptID != "address" || m.calls != 1 || wait.calls != 1 {
		t.Fatalf("pending %+v invocation=%q model=%d calls=%d err=%v", saved, invocation, m.calls, wait.calls, first.guard.Err())
	}
	// A mixed permission wakeup without all task results must carry the
	// original binding forward unchanged, and never execute the wait again.
	next, _ := attempt()
	hooks := &interaction.ExecutionHooks{TaskWaitsEnabled: true, Broker: wait, Targets: map[string]interaction.PermissionResume{"approval": {IntentID: "intent"}}}
	pending, err := next.ResumeWaits(t.Context(), saved, hooks)
	if err != nil || len(pending) != 0 || !slices.Equal(next.guard.TaskWaits(), saved) || wait.calls != 1 {
		t.Fatalf("mixed resume %+v %v", pending, err)
	}
	hooks.Targets = nil
	last, r := attempt()
	if _, err = last.ResumeWaits(t.Context(), saved, hooks); !errors.Is(err, harness.ErrExecutionWaitingInput) {
		t.Fatal(err)
	}
	bad := saved[0].Wait
	bad.AfterVersion++
	hooks.WaitTargets = map[string]interaction.TaskWait{"address": bad}
	if _, err = last.ResumeWaits(t.Context(), saved, hooks); !errors.Is(err, harness.ErrTaskOriginConflict) {
		t.Fatal(err)
	}
	wait.ready = true
	hooks.WaitTargets["address"] = saved[0].Wait
	parts, err := last.ResumeWaits(t.Context(), saved, hooks)
	if err != nil || len(parts) != 1 || parts[0].FunctionResponse.Response["result"] != "finished" {
		t.Fatalf("wrong wakeup %v %v", parts, err)
	}
	for _, err := range r.Resume(t.Context(), "user", "native", invocation, &genai.Content{Role: genai.RoleUser, Parts: parts}, agent.RunConfig{}) {
		if err != nil {
			t.Fatal(err)
		}
	}
	if last.guard.Err() != nil || len(last.guard.TaskWaits()) != 0 || m.calls != 2 || wait.calls != 2 || receiptsWritten != 1 {
		t.Fatalf("err=%v model=%d waits=%d receipts=%d", last.guard.Err(), m.calls, wait.calls, receiptsWritten)
	}
}
