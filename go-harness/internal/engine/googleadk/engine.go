// Package googleadk runs a host-admitted execution through Google ADK.
// The host chooses the immutable session owner before calling Run or Resume.
package googleadk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"strings"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/agents"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/continuation"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/goalflow"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/guard"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/hosttools"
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
	"google.golang.org/adk/v2/session/compaction"
	"google.golang.org/genai"
)

type Binding struct {
	AppName, UserID, NativeSessionID string
	Generation                       int64
}

// Attempt contains only resources pinned by the execution host. Cleanup
// always runs after the Runner's event iterator (including cancellation).
type Attempt struct {
	ACP                   *guard.ACPJob
	AcquireRoleIO         func(context.Context, string) (func(), error)
	Foreground            *Foreground
	Roles                 map[string]agents.Spec
	RoleCatalog           json.RawMessage
	Metrics               *provider.Metrics
	Compaction            *compaction.Config
	BeforeModel           []llmagent.BeforeModelCallback
	PostRun               func(context.Context, string) error
	GoalPlan              *goalflow.Plan
	Goal                  string
	Policy                []any
	Temperature           *float32
	RoleID                string
	Route                 harness.ModelRoute
	Instruction           string
	OutputLimit, MaxCalls int
	Media                 harness.MediaConfig
	Thinking              harness.ThinkingConfig
	Efforts               []string
	Tools                 *hosttools.Set
	State                 json.RawMessage
	Cleanup               func() error
}

type Engine struct {
	Sessions    session.Service
	Checkpoints Checkpoints
	// A worker uses its task-scoped key and pins the contract before dispatch.
	TaskID      string
	WorkerRole  agents.Invocation
	Draining    func() bool
	PinContract func(context.Context, string) error
	Assets      harness.AssetResolver
	Receipts    guard.ReceiptReader
	Ledger      *budget.Ledger
	Secrets     *secrets.Vault
	Binding     func(context.Context, harness.RunRequest) (Binding, error)
	Open        func(context.Context, Binding, harness.RunRequest, json.RawMessage, harness.PermissionHandler, harness.EventHandler) (Attempt, error)
}

var _ harness.Engine = (*Engine)(nil)

func (e *Engine) DurableExecutions() bool { return e.Ledger != nil }
func (e *Engine) SteeringSupported() bool { return e.DurableExecutions() }
func (e *Engine) Run(ctx context.Context, req harness.RunRequest, emit harness.EventHandler, live harness.PermissionHandler) (harness.RunResult, error) {
	return e.execute(ctx, req, "", emit, live)
}
func (e *Engine) Resume(ctx context.Context, req harness.RunRequest, key string, emit harness.EventHandler, live harness.PermissionHandler) (harness.RunResult, error) {
	if key == "" {
		return harness.RunResult{}, harness.ErrCheckpointInvalid
	}
	return e.execute(ctx, req, key, emit, live)
}

func (e *Engine) execute(ctx context.Context, req harness.RunRequest, key string, emit harness.EventHandler, live harness.PermissionHandler) (result harness.RunResult, retErr error) {
	ctx = platform.WithTimeProvider(ctx, func() time.Time { return time.Now().UTC() })
	caller := ctx
	var postRunAvailable, postRunInvoked bool
	defer func() {
		if errors.Is(retErr, harness.ErrNoProgress) {
			result.Limit = "no_progress"
		}
		// A hard host quota is a normal stop for a user turn. A worker
		// needs the error to settle its own task and release its lease.
		if e.TaskID == "" && retErr != nil && emit != nil {
			if reason, resource, ok := quotaStop(retErr); ok {
				result = harness.RunResult{StopReason: reason, Limit: resource}
				retErr = emit(context.WithoutCancel(ctx), harness.RunEvent{SessionID: req.Session.ID, RunID: req.RunID, Kind: "budget_exhausted", Text: "run " + resource + " budget exhausted"})
			}
		}
		// Set this evidence only after quota normalization and cleanup. A
		// suspended turn can still finish and run its hook after resumption.
		result.OptionalPostRunSkipped = retErr == nil && caller.Err() == nil && postRunAvailable && !postRunInvoked &&
			result.StopReason != "waiting_input" && result.StopReason != "suspended" && result.StopReason != "cancelled"
	}()
	if req.Session.ID == "" || req.RunID == "" || emit == nil || e.Binding == nil || e.Sessions == nil || e.Open == nil || e.Checkpoints == nil {
		return result, harness.ErrInvalidInput
	}
	b, err := e.Binding(ctx, req)
	if err != nil {
		return result, err
	}
	hooks := interaction.FromContext(ctx)
	scope, ok := budget.ScopeFromContext(ctx)
	if e.Ledger != nil && (!ok || scope.RootBudgetID != req.RootBudgetID || hooks == nil) {
		return result, budget.ErrScope
	}
	permits := &permissions{hooks: hooks, pending: map[string]approval{}}
	authorize := live
	if hooks != nil {
		authorize = permits.decide
	}
	next := checkpointFor(b, req)
	var prior checkpointData
	var input *genai.Content
	var pinned json.RawMessage
	if key != "" {
		prior, err = e.load(ctx, key, next)
		if err != nil {
			return result, err
		}
		if hooks == nil || prior.TaskWaitsEnabled != hooks.TaskWaitsEnabled {
			return result, harness.ErrExecutionUnresumable
		}
		if prior.ResumeModel != "" {
			if !e.validModelResume(prior, hooks) {
				return result, harness.ErrExecutionUnresumable
			}
		} else {
			if len(prior.Approvals)+len(prior.TaskWaits)+len(prior.Delegations) == 0 {
				return result, harness.ErrExecutionUnresumable
			}
			if err = e.validateRoles(ctx, b, req, prior, hooks); err == nil {
				input, err = permits.localResponse(prior.Approvals)
			}
		}
		pinned = prior.Extension
	} else {
		if hooks != nil && hooks.InputSource != nil {
			req.Input = hooks.InputSource.Input
			pinned = hooks.InputSource.PinnedExtension
		}
		input, err = provider.Input(ctx, req, e.Assets)
	}
	if err != nil {
		return result, err
	}

	if len(prior.RoleCatalog) != 0 {
		ctx = context.WithValue(ctx, roleCatalogKey{}, prior.RoleCatalog)
	}
	a, err := e.Open(ctx, b, req, pinned, authorize, emit)
	postRunAvailable = a.PostRun != nil
	if a.Cleanup != nil {
		defer func() { retErr = errors.Join(retErr, a.Cleanup()) }()
	}
	if err != nil {
		return result, err
	}
	if a.Tools == nil || a.OutputLimit < 0 || a.OutputLimit > 1<<30 {
		return result, harness.ErrInvalidInput
	}
	next.TaskWaitsEnabled = hooks != nil && hooks.TaskWaitsEnabled
	next.Extension = a.State
	next.RoleCatalog = a.RoleCatalog
	// Bind the public route and the admitted resources, never a credential.
	next.Contract, err = contract([]any{a.Route.Provider, a.Route.BaseURL, a.Route.Model, a.Route.API, a.Route.OutputTokenParameter, req.Session.ConfigVersion, req.Session.RoleRevision, req.Session.RouteRevision, a.OutputLimit, a.MaxCalls, a.Thinking, a.Efforts, req.Session.ThinkingMode, req.Session.ReasoningEffort, a.Roles, a.State, a.Goal, a.Policy})
	if err != nil {
		return result, err
	}
	if key != "" && prior.Contract != next.Contract {
		return result, harness.ErrExecutionUnresumable
	}

	cfg := llmagent.Config{Name: "lead", Tools: a.Tools.Tools, Toolsets: a.Tools.Toolsets, InstructionProvider: func(agent.ReadonlyContext) (string, error) { return a.Instruction, nil }, GenerateContentConfig: &genai.GenerateContentConfig{MaxOutputTokens: int32(a.OutputLimit)}}
	private := hooks != nil && hooks.InputSource != nil && hooks.InputSource.RoleContext != nil
	// A foreground role can resume in a background task. Keep its original
	// author so ADK still pairs its tool calls with their saved responses.
	if private || e.TaskID != "" && strings.HasPrefix(e.WorkerRole.ID, "role/") {
		cfg.Name = "worker"
	}
	if e.PinContract != nil {
		if err = e.PinContract(ctx, next.Contract); err != nil {
			return result, err
		}
	}
	cfg.GenerateContentConfig.Temperature = a.Temperature
	cfg.BeforeModelCallbacks = a.BeforeModel
	stoppedRecovery := !private && e.TaskID == "" && interaction.HasStoppedToolRecovery(ctx)
	if stoppedRecovery {
		a.Instruction += "\n\n" + stoppedToolInstruction
		cfg.BeforeModelCallbacks = append(cfg.BeforeModelCallbacks, closeStoppedCalls)
	}
	provider.Media(&cfg, req.Session, e.Assets, a.Media, a.Route.Model)
	if a.Metrics != nil && !private && e.TaskID == "" && !req.Session.IsReadOnly() && req.Session.Mode != "plan" &&
		(a.Media.SupportsImageGeneration(req.Session.Model) || a.Media.SupportsImageGeneration(a.Route.Model)) {
		a.Metrics.ImageGeneration = true
	}
	if err = provider.ModelWithTuning(ctx, a.Route, &cfg, req.Session, a.Thinking, a.Efforts, a.Metrics); err != nil {
		return result, err
	}
	var drain *modelDrain
	if e.TaskID != "" && e.Draining != nil && a.Metrics != nil && e.Ledger != nil {
		drain = &modelDrain{wanted: prior.ResumeModel, draining: e.Draining}
		a.Metrics.CanceledBeforeResponse = drain.canceled
	} else if prior.ResumeModel != "" {
		return result, harness.ErrExecutionUnresumable
	}
	root, err := goalflow.New(cfg, a.GoalPlan)
	if err != nil {
		return result, err
	}
	if a.RoleID == "" {
		a.RoleID = req.Session.Role
	}
	var preModel func(*model.LLMRequest) error
	if drain != nil {
		preModel = drain.before
	}
	var slots *plugin.Plugin
	var pauseSlot func(context.Context) (func(context.Context) error, error)
	if a.AcquireRoleIO != nil {
		var stop context.CancelCauseFunc
		ctx, stop = context.WithCancelCause(ctx)
		defer stop(nil)
		calls := new(int)
		if a.ACP != nil {
			calls = nil
		}
		var release func()
		slots, release, pauseSlot, err = roleSlots(a.AcquireRoleIO, stop, 0, calls)
		if err != nil {
			return result, err
		}
		defer release()
	}
	g, err := guard.New(guard.Config{
		ACP: a.ACP, Live: live,
		Progress: prior.Progress,
		Metrics:  a.Metrics,
		Sessions: e.Sessions,
		AppName:  b.AppName, UserID: b.UserID, NativeSessionID: b.NativeSessionID, SessionID: req.Session.ID, RunID: req.RunID, RoleID: a.RoleID, ConfigVersion: req.Session.ConfigVersion,
		Secrets: e.Secrets, Receipts: e.Receipts, Emit: emit, Authorize: a.Tools.Authorize, Prepare: a.Tools.Prepare, Source: a.Tools.Source,
		Ledger: e.Ledger, Scope: scope, PreModel: preModel, PauseModelSlot: pauseSlot, Estimate: func(r *model.LLMRequest) (int64, int, error) {
			return estimate(r, a.OutputLimit)
		},
	})
	if err != nil {
		return result, err
	}
	a.Tools.Bind(g)
	if key != "" && prior.ResumeModel == "" {
		if err = a.resumeCalls(ctx, req, prior, g, input, hooks); err != nil {
			return result, err
		}
		if len(input.Parts) == 0 {
			next.Invocation, next.Progress, next.TaskWaits = prior.Invocation, prior.Progress, g.TaskWaits()
			next.Delegations, err = a.Foreground.collect(g)
			if err != nil || len(next.Delegations) == 0 {
				return result, errors.Join(harness.ErrExecutionConflict, err)
			}
			if err := e.suspend(ctx, next, hooks); err != nil {
				return result, err
			}
			return harness.RunResult{StopReason: "waiting_input"}, nil
		}
	}
	runnerSessions := e.Sessions
	if stoppedRecovery {
		runnerSessions = stoppedRecoverySessions{Service: e.Sessions}
	}
	rc := runner.Config{AppName: b.AppName, Agent: root, SessionService: runnerSessions, Compaction: a.Compaction}
	if slots != nil {
		rc.PluginConfig.Plugins = []*plugin.Plugin{slots, g.Plugin()}
	} else {
		rc.PluginConfig.Plugins = []*plugin.Plugin{g.Plugin()}
	}
	if prior.ResumeModel != "" {
		bind, err := plugin.New(plugin.Config{Name: "deerflow_resume_model", BeforeRunCallback: g.ResumeModel})
		if err != nil {
			return result, err
		}
		rc.PluginConfig.Plugins = append(rc.PluginConfig.Plugins, bind)
	}
	r, err := continuation.New(rc)
	if err != nil {
		return result, err
	}
	runCfg := agent.RunConfig{StreamingMode: agent.StreamingModeSSE, MaxLLMCalls: a.MaxCalls}
	var output provider.Output
	var final, limited, refused bool
	var answer strings.Builder
	var events iter.Seq2[*session.Event, error]
	if key != "" && prior.ResumeModel == "" {
		events = r.Resume(ctx, b.UserID, b.NativeSessionID, prior.Invocation, input, runCfg)
	} else {
		// A released model drain starts a new invocation over the same
		// authenticated ADK history. Nil adds no prompt or function response.
		events = r.Run(ctx, b.UserID, b.NativeSessionID, input, runCfg)
		if key == "" && !private && e.TaskID == "" && input != nil && a.ACP == nil && a.Compaction != nil && a.Compaction.TokenThreshold > 1 {
			events = compactRejectedPrompt(ctx, events, rc, b, runCfg, g)
		}
	}
	var interrupted bool
	if drain != nil {
		defer func() {
			if interrupted && g.Err() == nil && !final && !limited {
				if ok, err := e.stageModelDrain(ctx, drain, next, g, hooks); err != nil {
					retErr = errors.Join(retErr, err)
				} else if ok {
					result, retErr = harness.RunResult{StopReason: "suspended"}, nil
				}
			}
		}()
	}
	for event, runErr := range events {
		// The provider can surface the closed SSE body as a missing terminal
		// marker on cancellation. Preserve the host's cancellation identity
		// and any independent accounting or persistence failure.
		if ctx.Err() != nil && (runErr == nil || errors.Is(runErr, context.Canceled) || errors.Is(runErr, harness.ErrModelResponseInvalid) || errors.Is(runErr, provider.ErrMissingTerminal)) {
			interrupted = onlyModelCancellation(runErr)
			if drain != nil && !interrupted && errors.Is(runErr, context.Canceled) {
				return result, errors.Join(runErr, g.Err())
			}
			return result, errors.Join(ctx.Err(), g.Err())
		}
		if runErr != nil {
			return result, errors.Join(runErr, g.Err())
		}
		if event == nil {
			continue
		}
		if err = g.Err(); err != nil {
			return result, err
		}
		if event.InvocationID != "" {
			next.Invocation = event.InvocationID
		}
		if err = permits.requests(event, &next); err != nil {
			return result, err
		}
		updates, projectionErr := output.Events(event)
		for _, update := range updates {
			if private {
				continue
			}
			update.SessionID, update.RunID = req.Session.ID, req.RunID
			// Channels and schedules filter by the public root agent name.
			// Keep ADK's private author unchanged in native session history.
			if update.AgentName == "lead" {
				update.AgentName = "deerflow"
			}
			if update.Kind == "output_limit" {
				limited = true
			}
			if err = emit(ctx, update); err != nil {
				return result, err
			}
		}
		if projectionErr != nil {
			return result, projectionErr
		}
		if !event.Partial && event.Author == "goal_judge" && len(event.Routes) > 0 {
			// A goal continuation starts a new turn; clear the previous turn's
			// final answer state so a failed or suspended continuation cannot
			// report stale completion.
			final, limited, refused = false, false, false
			answer.Reset()
		}
		if !event.Partial && event.Author == cfg.Name && event.Content != nil && event.Content.Role == genai.RoleModel {
			limited = event.FinishReason == genai.FinishReasonMaxTokens
		}
		if !event.Partial && event.Author == cfg.Name && event.IsFinalResponse() && event.Content != nil && event.Content.Role == genai.RoleModel && len(event.LongRunningToolIDs) == 0 {
			final = true
			refused = event.FinishReason == genai.FinishReasonSafety
			answer.Reset()
			for _, p := range event.Content.Parts {
				if p != nil && !p.Thought {
					answer.WriteString(p.Text)
				}
			}
		}
	}
	if err = errors.Join(ctx.Err(), g.Err()); err != nil {
		interrupted = ctx.Err() == context.Canceled
		return result, err
	}
	next.TaskWaits = g.TaskWaits()
	next.Delegations, err = a.Foreground.collect(g)
	if err != nil {
		return result, err
	}
	if len(next.Approvals)+len(next.TaskWaits)+len(next.Delegations) > 0 {
		next.Progress = g.Progress()
		if err = e.suspend(ctx, next, hooks); err != nil {
			return result, err
		}
		return harness.RunResult{StopReason: "waiting_input"}, nil
	}
	if !final {
		return result, fmt.Errorf("%w: ADK ended without a terminal response", harness.ErrModelResponseInvalid)
	}
	if key != "" {
		if hooks.StageCheckpoint == nil {
			return result, harness.ErrExecutionConflict
		}
		if err = hooks.StageCheckpoint(ctx, interaction.StagedExecutionCheckpoint{ID: key, Remove: true}); err != nil {
			return result, err
		}
	}
	if limited {
		return harness.RunResult{StopReason: "max_tokens"}, nil
	}
	if refused {
		return harness.RunResult{StopReason: "refusal"}, nil
	}
	if a.PostRun != nil && answer.Len() > 0 {
		postRunInvoked = true
		if err = a.PostRun(ctx, answer.String()); err != nil {
			return result, err
		}
	}
	return harness.RunResult{StopReason: "end_turn"}, nil
}

// The same quota can surface through the guard and the Runner. Never hide
// a joined persistence error, a temporary hold, or an unrelated failure.
func quotaStop(err error) (reason, resource string, ok bool) {
	switch e := err.(type) {
	case *budget.LimitError:
		if e.Temporary {
			return "", "", false
		}
		switch e.Resource {
		case "model_calls", "tool_calls":
			return "max_turn_requests", e.Resource, true
		case "tokens":
			return "max_tokens", e.Resource, true
		case "time":
			return "cancelled", e.Resource, true
		}
	case *budget.PersistenceError:
		return "", "", false
	case interface{ Unwrap() []error }:
		for _, part := range e.Unwrap() {
			stop, name, matched := quotaStop(part)
			if !matched || resource != "" && resource != name {
				return "", "", false
			}
			reason, resource = stop, name
		}
		return reason, resource, resource != ""
	case interface{ Unwrap() error }:
		return quotaStop(e.Unwrap())
	}
	return "", "", false
}

// The guard sees the durable media references, before the model callback
// resolves their bytes. Count those assets separately from the prompt.
func estimate(r *model.LLMRequest, output int) (int64, int, error) {
	data, err := json.Marshal(r)
	if err != nil {
		return 0, 0, err
	}
	n := budget.EstimatedTextTokens(data) + int64(len(r.Contents))*8
	for _, c := range r.Contents {
		if c == nil {
			continue
		}
		for _, p := range c.Parts {
			if p == nil {
				continue
			}
			if p.FunctionResponse != nil {
				if raw, ok := p.FunctionResponse.Response["deerflow_tool_images"]; ok {
					data, err := json.Marshal(raw)
					var images []json.RawMessage
					if err != nil || json.Unmarshal(data, &images) != nil {
						return 0, 0, harness.ErrInvalidInput
					}
					n += 4096 * int64(len(images))
				}
			}
			if p.FileData == nil {
				continue
			}
			var ref harness.AssetRef
			if json.Unmarshal([]byte(p.FileData.DisplayName), &ref) != nil || ref.Size <= 0 {
				return 0, 0, harness.ErrInvalidInput
			}
			switch ref.Kind {
			case harness.AssetImage:
				n += 4096
			case harness.AssetAudio:
				bytesPerToken := int64(800)
				if ref.MimeType == "audio/wav" {
					bytesPerToken = 3200
				}
				n += 1 + (ref.Size-1)/bytesPerToken
			default:
				return 0, 0, harness.ErrInvalidInput
			}
		}
	}
	return n, output, nil
}
