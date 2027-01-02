package googleadk

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"strings"
	"sync"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/agents"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/continuation"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/guard"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/provider"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/platform"
	"google.golang.org/adk/v2/plugin"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/genai"
)

// RunRole isolates the foreground role's state and plugins. AgentTool inherits
// the parent's plugins, which are bound to a different native session, model
// budget and approval scope. Only the host ledger is shared across siblings.
func (e *Engine) RunRole(ctx context.Context, b Binding, req harness.RunRequest, in agents.Invocation, prompt string, a Attempt, emit harness.EventHandler, acquire func(context.Context, string) (func(), error), delivery *RoleDelivery) (answer string, err error) {
	ctx = platform.WithTimeProvider(ctx, func() time.Time { return time.Now().UTC() })
	scope, ok := budget.ScopeFromContext(ctx)
	if !ok || scope.RootBudgetID != in.RootID || req.RootBudgetID != in.RootID || a.Tools == nil || in.ID == "" || in.Depth < 1 || in.Depth > 3 || (in.Depth == 1) != (in.ParentID == "") || acquire == nil {
		return "", budget.ErrScope
	}
	ctx = secrets.Disallow(ctx)
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	defer func() {
		if cause := context.Cause(ctx); cause != nil {
			answer = ""
			err = errors.Join(err, cause)
		}
	}()
	// Keep the parent's dispatch fence without letting a child consume a
	// correction addressed to the foreground agent or its background worker.
	if feed, ok := interaction.Steering(ctx); ok {
		ctx = interaction.WithSteering(ctx, interaction.SteeringFeed{Pending: feed.Pending})
	}
	if feed, ok := interaction.TaskSteering(ctx); ok {
		ctx = interaction.WithTaskSteering(ctx, interaction.SteeringFeed{Pending: feed.Pending})
	}
	var svc session.Service
	var id string
	var state, prior checkpointData
	if delivery != nil {
		if !delivery.permitsValid() || e.Sessions == nil || e.Ledger == nil {
			return "", harness.ErrExecutionConflict
		}
		private := roleBinding(b, in.ID)
		id, svc = private.NativeSessionID, e.Sessions
		state = checkpointFor(private, req)
		state.Contract, err = contract([]any{in.Spec.Version, a.Route.Provider, a.Route.BaseURL, a.Route.Model, a.Route.API, a.Route.OutputTokenParameter, a.Instruction, a.Thinking, a.Efforts, a.Media, a.OutputLimit, a.MaxCalls})
		if err != nil {
			return "", err
		}
		if delivery.Resume() {
			saved := delivery.prior
			prior = saved.State
			if saved.ID != in.ID || saved.Name != in.Spec.Name || saved.Version != in.Spec.Version || prior.Contract != state.Contract || prior.Native != private || prompt != "" {
				return "", harness.ErrExecutionUnresumable
			}
			state.Invocation = prior.Invocation
		} else {
			if _, err = svc.Create(ctx, &session.CreateRequest{AppName: b.AppName, UserID: b.UserID, SessionID: id}); err != nil {
				return "", err
			}
		}
	} else {
		svc = session.InMemoryService()
		created, err := svc.Create(ctx, &session.CreateRequest{AppName: b.AppName, UserID: b.UserID})
		if err != nil {
			return "", err
		}
		id = created.Session.ID()
	}
	cfg := llmagent.Config{Name: "worker", Tools: a.Tools.Tools, Toolsets: a.Tools.Toolsets, InstructionProvider: func(agent.ReadonlyContext) (string, error) { return a.Instruction, nil }, GenerateContentConfig: &genai.GenerateContentConfig{MaxOutputTokens: int32(a.OutputLimit)}}
	if v := in.Spec.ModelSettings.Temperature; v != nil {
		t := float32(*v)
		cfg.GenerateContentConfig.Temperature = &t
	}
	provider.Media(&cfg, req.Session, e.Assets, a.Media, a.Route.Model)
	if err = provider.ModelWithTuning(ctx, a.Route, &cfg, req.Session, a.Thinking, a.Efforts, a.Metrics); err != nil {
		return "", err
	}
	worker, err := llmagent.New(cfg)
	if err != nil {
		return "", err
	}
	report := func(c context.Context, event harness.RunEvent) error {
		event.SessionID, event.RunID, event.AgentName = req.Session.ID, req.RunID, in.Spec.Name
		return emit(c, event)
	}
	authorize := func(c context.Context, p harness.PermissionRequest) (harness.PermissionDecision, error) {
		// An extension whose name resembles a read tool does not inherit
		// builtin provenance from an ancestor or a full-access session.
		if (delivery != nil || in.Depth > 1) && (!p.TrustedBuiltin || !secrets.Disallowed(c)) {
			return harness.RejectOnce, nil
		}
		return a.Tools.Authorize(c, p)
	}
	calls := in.Spec.MaxTurns
	if calls <= 0 {
		calls = a.MaxCalls
	}
	state.RoleCalls = prior.RoleCalls
	slots, release, pauseSlot, err := roleSlots(acquire, stop, calls, &state.RoleCalls)
	if err != nil {
		return "", err
	}
	defer release()
	g, err := guard.New(guard.Config{ForegroundRole: delivery != nil, Progress: prior.Progress, AppName: b.AppName, UserID: b.UserID, NativeSessionID: id, SessionID: req.Session.ID, RunID: req.RunID, RoleID: in.ID, ConfigVersion: req.Session.ConfigVersion,
		Sessions: svc, Receipts: e.Receipts, Emit: report, Authorize: authorize, Prepare: a.Tools.Prepare, Source: a.Tools.Source, Ledger: e.Ledger, Scope: scope, Metrics: a.Metrics,
		PauseModelSlot: pauseSlot,
		Estimate:       func(r *model.LLMRequest) (int64, int, error) { return estimate(r, a.OutputLimit) }})
	if err != nil {
		return "", err
	}
	a.Tools.Bind(g)
	rc := runner.Config{AppName: b.AppName, Agent: worker, SessionService: svc}
	rc.PluginConfig.Plugins = []*plugin.Plugin{slots, g.Plugin()}
	r, err := continuation.New(rc)
	if err != nil {
		return "", err
	}
	var text strings.Builder
	runCfg := agent.RunConfig{StreamingMode: agent.StreamingModeSSE, MaxLLMCalls: calls}
	var events iter.Seq2[*session.Event, error]
	if delivery != nil && delivery.Resume() {
		input, err := delivery.permits.localResponse(prior.Approvals)
		if err != nil {
			return "", err
		}
		if err = a.resumeCalls(ctx, req, prior, g, input, interaction.FromContext(ctx)); err != nil {
			return "", err
		}
		if len(input.Parts) > 0 {
			events = r.Resume(ctx, b.UserID, id, prior.Invocation, input, runCfg)
		} else {
			events = func(func(*session.Event, error) bool) {}
		}
	} else {
		events = r.Run(ctx, b.UserID, id, genai.NewContentFromText(prompt, genai.RoleUser), runCfg)
	}
	var out provider.Output
	for event, err := range events {
		if err != nil || g.Err() != nil {
			return "", errors.Join(err, g.Err())
		}
		if event == nil || event.Partial {
			continue
		}
		if event.ErrorCode != "" || event.Interrupted || (delivery == nil && len(event.LongRunningToolIDs) != 0) {
			return "", harness.ErrExecutionUnresumable
		}
		if delivery != nil {
			if event.InvocationID != "" {
				if state.Invocation != "" && state.Invocation != event.InvocationID {
					return "", harness.ErrExecutionConflict
				}
				state.Invocation = event.InvocationID
			}
			if err = delivery.permits.requests(event, &state); err != nil {
				return "", err
			}
		}
		if event.UsageMetadata != nil || event.FinishReason != "" {
			updates, err := out.Events(event)
			if err != nil {
				return "", err
			}
			for _, u := range updates {
				if u.Kind == "usage" {
					if err = report(ctx, u); err != nil {
						return "", err
					}
				}
			}
		}
		if event.Author == "worker" && event.IsFinalResponse() && event.Content != nil && event.Content.Role == genai.RoleModel && len(event.LongRunningToolIDs) == 0 {
			text.Reset()
			for _, p := range event.Content.Parts {
				if p != nil && !p.Thought {
					text.WriteString(p.Text)
				}
			}
		}
	}
	if err = errors.Join(ctx.Err(), g.Err()); err != nil {
		return "", err
	}
	if delivery != nil {
		if state.Invocation == "" {
			return "", harness.ErrExecutionUnresumable
		}
		state.TaskWaits = g.TaskWaits()
		state.TaskWaitsEnabled = delivery.permits.hooks.TaskWaitsEnabled
		state.Delegations, err = a.Foreground.collect(g)
		if err != nil {
			return "", err
		}
		state.Progress = g.Progress()
		state.Head, err = e.history(ctx, state.Native)
		if err != nil {
			return "", err
		}
		delivery.suspended = len(state.Approvals)+len(state.Delegations)+len(state.TaskWaits) > 0
		delivery.next = roleCheckpoint{ID: in.ID, Name: in.Spec.Name, Version: in.Spec.Version, State: state, Complete: !delivery.suspended}
		if delivery.suspended {
			return "", nil
		}
	}
	if text.Len() == 0 {
		return "", fmt.Errorf("%w: empty role answer", harness.ErrModelResponseInvalid)
	}
	// Only the committed role can receive a completion notice from one of
	// its background children. The host derives the revision directly from
	// the native history under the task and role fences.
	if delivery != nil && len(in.Spec.DelegateTo) > 0 {
		if broker, ok := delivery.permits.hooks.Broker.(interaction.RoleContextBroker); ok {
			if err := broker.StageRoleContext(ctx, interaction.RoleContext{Invocation: in, SessionID: req.Session.ID, RunID: req.RunID}); err != nil {
				return "", err
			}
		}
	}
	return text.String(), nil
}

// Native ADK dispatches tools while consuming the terminal model event.
// Release the model slot on that callback, before a task starts. Other
// parallel tools retain their own references until their callbacks finish.
func roleSlots(acquire func(context.Context, string) (func(), error), stop context.CancelCauseFunc, limit int, consumed *int) (*plugin.Plugin, func(), func(context.Context) (func(context.Context) error, error), error) {
	var active sync.Map
	acquireSlot := func(ctx context.Context, key any, kind string) error {
		done, err := acquire(ctx, kind)
		if err == nil {
			if _, used := active.LoadOrStore(key, done); !used {
				return nil
			}
			done()
			err = agents.ErrInvocationConflict
		}
		stop(err)
		return err
	}
	release := func(key any) {
		if done, ok := active.LoadAndDelete(key); ok {
			done.(func())()
		}
	}
	const modelKey = "model"
	pauseModel := func(_ context.Context) (func(context.Context) error, error) {
		if consumed == nil {
			return nil, nil
		}
		if _, had := active.Load(modelKey); !had {
			return nil, nil
		}
		release(modelKey)
		return func(c context.Context) error {
			return acquireSlot(c, modelKey, "model")
		}, nil
	}
	slots, err := plugin.New(plugin.Config{
		Name: "deerflow_role_io",
		BeforeModelCallback: func(c agent.Context, _ *model.LLMRequest) (*model.LLMResponse, error) {
			// A host-fixed ACP turn returns from the before-model plugin.
			// Only the remote tool performs I/O and earns a worker slot.
			if consumed == nil {
				return nil, nil
			}
			// A confirmation starts another Runner.Run. Keep the role's
			// original ceiling across those native per-Run counters.
			if limit > 0 && *consumed >= limit {
				return nil, agent.ErrLLMCallsLimitExceeded
			}
			*consumed++
			return nil, acquireSlot(c, modelKey, "model")
		},
		AfterModelCallback: func(_ agent.Context, r *model.LLMResponse, err error) (*model.LLMResponse, error) {
			if err != nil || r == nil || !r.Partial {
				release(modelKey)
			}
			return nil, nil
		},
		OnModelErrorCallback: func(_ agent.Context, _ *model.LLMRequest, _ error) (*model.LLMResponse, error) {
			release(modelKey)
			return nil, nil
		},
		BeforeToolCallback: func(c agent.Context, item tool.Tool, _ map[string]any) (map[string]any, error) {
			if item.Name() == "task" || item.Name() == "task_wait" {
				return nil, nil
			}
			return nil, acquireSlot(c, c, "tool")
		},
		AfterToolCallback: func(c agent.Context, _ tool.Tool, _, _ map[string]any, _ error) (map[string]any, error) {
			release(c)
			return nil, nil
		},
	})
	return slots, func() { active.Range(func(key, _ any) bool { release(key); return true }) }, pauseModel, err
}
