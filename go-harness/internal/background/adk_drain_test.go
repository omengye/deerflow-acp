package background

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	bt "github.com/cloudwego/eino/adk/backgroundtask"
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
)

type drainModel struct{ calls atomic.Int32 }

func (*drainModel) Name() string                     { return "drain-script" }
func (*drainModel) Capabilities() model.Capabilities { return model.Capabilities{} }
func (m *drainModel) GenerateContent(context.Context, *model.LLMRequest, bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		if m.calls.Add(1) != 1 {
			yield(nil, errors.New("unexpected second model call"))
			return
		}
		call := &genai.FunctionCall{ID: "call", Name: "probe", Args: map[string]any{}}
		yield(&model.LLMResponse{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{FunctionCall: call}}}}, nil)
	}
}

// Use ADK's real model and tool callback path. Draining a worker in the
// middle of a dispatched tool must never create a replayable checkpoint or
// allow a late callback to issue another effect using an uncancelled context.
func TestADKDrainDuringToolFencesDispatch(t *testing.T) {
	t.Run("in_flight", func(t *testing.T) { runDrainFixture(t, false) })
	t.Run("staged_confirmation", func(t *testing.T) { runDrainFixture(t, true) })
}

func runDrainFixture(t *testing.T, requireConfirmation bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var s *Service
	m := &drainModel{}
	var effects, joins atomic.Int32
	started := make(chan struct{})
	late := make(chan error, 1)
	cleanup := make(chan error, 1)
	var target string
	worker, err := functiontool.New(functiontool.Config{Name: "probe", Description: "Attempt-local fixture", RequireConfirmation: requireConfirmation}, func(c agent.Context, _ map[string]any) (map[string]any, error) {
		if effects.Add(1) != 1 || requireConfirmation {
			return nil, errors.New("unexpected tool dispatch")
		}
		close(started)
		select {
		case <-c.Done():
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		late <- s.CheckEffect(context.WithoutCancel(c))
		return nil, c.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	fence, err := plugin.New(plugin.Config{Name: "attempt_fence",
		BeforeModelCallback: func(c agent.Context, _ *model.LLMRequest) (*model.LLMResponse, error) { return nil, s.CheckEffect(c) },
		BeforeToolCallback: func(c agent.Context, _ tool.Tool, _ map[string]any) (map[string]any, error) {
			return nil, s.CheckEffect(c)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	a, err := llmagent.New(llmagent.Config{Name: "worker", Model: m, Tools: []tool.Tool{worker}})
	if err != nil {
		t.Fatal(err)
	}
	svc := session.InMemoryService()
	if _, err = svc.Create(ctx, &session.CreateRequest{AppName: "app", UserID: "user", SessionID: "child"}); err != nil {
		t.Fatal(err)
	}
	cfg := runner.Config{AppName: "app", Agent: a, SessionService: svc}
	cfg.PluginConfig.Plugins = []*plugin.Plugin{fence}
	r, err := runner.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	factory := &fixtureFactory{open: func(context.Context, TaskScope) (*Attempt, error) {
		return &Attempt{
			RunADK: func(work context.Context) (string, error) {
				for event, err := range r.Run(work, "user", "child", genai.NewContentFromText("start", genai.RoleUser), agent.RunConfig{}) {
					if err != nil {
						return "", err
					}
					for call := range event.FunctionCalls() {
						if call.Name != toolconfirmation.FunctionCallName {
							continue
						}
						original, err := toolconfirmation.OriginalCallFrom(call)
						if err != nil || original == nil || original.ID != "call" || !slices.Contains(event.LongRunningToolIDs, call.ID) {
							return "", errors.New("unbound confirmation")
						}
						target = call.ID
					}
				}
				if requireConfirmation && target != "" {
					// The manager sees only opaque bytes and the real ADK target.
					// A drain is neither a grant nor a reason to drop this request.
					if err := StageADKCheckpoint(work, []byte(target), []string{target}); err != nil {
						return "", err
					}
					close(started)
					select {
					case <-work.Done():
					case <-ctx.Done():
						return "", ctx.Err()
					}
					late <- s.CheckEffect(context.WithoutCancel(work))
				}
				return "", work.Err()
			},
			JoinAndClose: func(c context.Context) error {
				joins.Add(1)
				cleanup <- s.CheckEffect(c)
				return nil
			},
		}, nil
	}}
	s, _ = newFixture(t, func(c *Config) { c.AgentNames = []string{"fixture-v1"}; c.Attempts = factory })
	id := submitADKFixture(t, s)
	done := make(chan error, 1)
	go func() { done <- s.manager.Execute(ctx, id) }()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("worker stopped before dispatch: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err = s.DrainAndClose(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err = <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	for where, result := range map[string]chan error{"in-flight callback": late, "cleanup": cleanup} {
		select {
		case e := <-result:
			if !errors.Is(e, bt.ErrLeaseLost) {
				t.Fatalf("%s still authorized after drain: %v", where, e)
			}
		case <-ctx.Done():
			t.Fatalf("%s did not join", where)
		}
	}
	task, err := s.tasks.Get(ctx, id)
	if err != nil || task.Attempt != 1 || m.calls.Load() != 1 || joins.Load() != 1 {
		t.Fatalf("unexpected execution or cleanup count: %+v %v", task, err)
	}
	data, ok, err := s.store.Get(ctx, id+"/checkpoint")
	if err != nil {
		t.Fatal(err)
	}
	if requireConfirmation {
		var address adkAddress
		if effects.Load() != 0 || task.Status != bt.StatusWaitingInput || !ok || string(data) != target || json.Unmarshal(task.Checkpoint, &address) != nil || !slices.Equal(address.Targets, []string{target}) {
			t.Fatalf("drain dropped or authorized a pending confirmation: %+v", task)
		}
	} else if effects.Load() != 1 || task.Status != bt.StatusFailed || task.ResultError != bt.ErrDrainCheckpointUnavailable.Error() || len(task.Checkpoint) != 0 || ok {
		t.Fatalf("unsafe drain: %+v", task)
	}
	if countRows(t, s.store, "harness_background_child_leases") != 0 {
		t.Fatal("task retained its child lease")
	}
}

func TestADKDrainPreflightRechecksLeaseAfterOpen(t *testing.T) {
	for _, q := range []string{"UPDATE eino_background_tasks SET lease_expires_at=1 WHERE id=?", "UPDATE harness_background_child_leases SET attempt=attempt+1 WHERE task_id=?"} {
		s, _ := newFixture(t, func(c *Config) { c.AgentNames = []string{"fixture-v1"}; c.Attempts = &fixtureFactory{} })
		id := submitADKFixture(t, s)
		task, ctx, _ := claimFixture(t, s, id)
		v := ctx.Value(attemptContextKey{}).(*attemptContext)
		v.attempt = &Attempt{RunADK: func(context.Context) (string, error) { t.Fatal("revoked attempt invoked ADK"); return "", nil }}
		if _, err := s.store.DB().Exec(q, id); err != nil {
			t.Fatal(err)
		}
		e := &managedExecutor{service: s}
		if result, err := e.executeADK(ctx, task, &controlRuntimeFixture{}, v); !errors.Is(err, bt.ErrLeaseLost) || result != nil {
			t.Fatal("stale lease", result, err)
		}
	}
}

func TestADKDrainNormalReturnClosesEffectsBeforeCleanup(t *testing.T) {
	for _, panics := range []bool{false, true} {
		var s *Service
		fenced := make(chan bool, 1)
		factory := &fixtureFactory{open: func(context.Context, TaskScope) (*Attempt, error) {
			return &Attempt{RunADK: func(c context.Context) (string, error) {
				if panics {
					panic("runner failed")
				}
				return "done", nil
			}, JoinAndClose: func(c context.Context) error {
				scope, _ := ScopeFromContext(c)
				fenced <- errors.Is(s.CheckEffect(c), bt.ErrLeaseLost) && s.CheckpointsForAttempt().Set(c, scope.Binding.TaskID+"/checkpoint", []byte("late")) != nil
				return nil
			}}, nil
		}}
		s, _ = newFixture(t, func(c *Config) { c.AgentNames = []string{"fixture-v1"}; c.Attempts = factory })
		id := submitADKFixture(t, s)
		if err := s.manager.Execute(t.Context(), id); err != nil {
			t.Fatal(err)
		}
		if len(fenced) != 1 || !<-fenced {
			t.Fatal("cleanup retained execution authority")
		}
		want := bt.StatusCompleted
		if panics {
			want = bt.StatusFailed
		}
		if task, err := s.tasks.Get(t.Context(), id); err != nil || task.Status != want {
			t.Fatal(task, err)
		}
	}
}
