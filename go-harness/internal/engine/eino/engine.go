// Package eino adapts Eino's native DeepAgent and managed Runner to the harness.
package eino

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cloudwego/eino/adk"
	einosession "github.com/cloudwego/eino/adk/session"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/agents"
	durablebudget "github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/circuitbreaker"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
	"github.com/omengye/deerflow-acp/go-harness/internal/mcp"
	"github.com/omengye/deerflow-acp/go-harness/internal/network"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
	"github.com/omengye/deerflow-acp/go-harness/internal/telemetry"
)

// Config is internal to the Eino adapter. Business and transport packages use
// harness.Engine, so alpha API changes stay at this boundary.
type Config struct {
	ProviderOwnsKey                               bool
	API                                           harness.ModelAPI
	Network                                       harness.NetworkConfig
	Provider, APIKey, BaseURL, Model, Instruction string
	OutputTokenParameter                          harness.OutputTokenParameter
	ModelRoutes                                   map[string]harness.ModelRoute
	AuxiliaryModel                                string
	ModelReasoningEfforts                         map[string][]string
	ModelThinking                                 map[string]harness.ThinkingConfig
	ModelOutputLimits                             map[string]harness.ModelOutputLimits
	Models                                        []harness.ConfigValue
	ChatModel                                     model.ToolCallingChatModel
	Tools                                         []tool.BaseTool
	// ToolFactory opens resources owned by this run, such as a pinned os.Root.
	// Cleanup runs after native execution and all tracked I/O have drained, even
	// when construction or execution fails. Static Tools remain caller-owned.
	ToolFactory func(context.Context, harness.RunRequest) ([]tool.BaseTool, func() error, error)
	// ExtensionFactory pins one snapshot for both tools and middleware. On
	// explicit resume, pinned is the state saved in the checkpoint envelope.
	ExtensionFactory   func(context.Context, harness.RunRequest, json.RawMessage) (RunExtensions, error)
	CheckpointStore    adk.CheckPointStore
	SessionStore       adk.SessionEventStore[*schema.Message]
	MaxIterations      int
	Budget             harness.BudgetLimits
	BudgetLedger       *durablebudget.Ledger
	Media              harness.MediaConfig
	AssetResolver      harness.AssetResolver
	ToolImageImporter  harness.ToolImageImporter
	ModelImageImporter harness.ModelImageImporter
	ToolOutputStore    harness.ToolOutputStore
	// Secrets seals secret_manage values in model output and restores
	// secret markers in workspace writes. Masking uses every open vault.
	Secrets          *secrets.Vault
	TaskContextStore harness.TaskContextStore
	WindowStore      harness.WindowStore
	GoalStore        harness.GoalStore
	GoalAutoContinue bool
	Compaction       harness.CompactionConfig
	// ContextWindows contains configured model context sizes. A missing size
	// suppresses ACP context occupancy rather than guessing from run budgets.
	ContextWindows map[string]int
	// Handlers extends native Eino middleware without introducing another loop.
	Handlers        []adk.ChatModelAgentMiddleware
	DisableSubAgent bool
	Subagents       *harness.SubagentsConfig
	Delegations     *agents.Controller
	ToolPolicy      harness.ToolPolicy
	PermissionMode  harness.PermissionMode
	PermissionRules harness.PermissionRuleSet
}

type Engine struct {
	config       Config
	model        model.ToolCallingChatModel
	roles        *agents.Registry
	models       *atomic.Pointer[ModelCatalog]
	breaker      *circuitbreaker.Registry
	roleOverride bool
}

func providerCircuitKey(snap ModelCatalog, modelName string) string {
	provider, baseURL, target := snap.Provider, snap.BaseURL, modelName
	if route, ok := snap.ModelRoutes[modelName]; ok {
		provider, baseURL = route.Provider, route.BaseURL
		if route.Model != "" {
			target = route.Model
		}
	}
	if target == "" {
		target = snap.Model
	}
	if provider == "" && snap.ChatModelInjected {
		provider = "injected"
	}
	return strings.ToLower(strings.TrimSpace(provider)) + "|" + strings.TrimRight(strings.TrimSpace(baseURL), "/") + "|" + strings.TrimSpace(target)
}

// ResetModelCircuit clears an open circuit breaker for the given model (or all
// models when modelName is empty), allowing an immediate retry.
func (e *Engine) ResetModelCircuit(modelName string) {
	if e == nil || e.breaker == nil {
		return
	}
	if strings.TrimSpace(modelName) == "" {
		e.breaker.ResetAll()
		return
	}
	e.breaker.Reset(providerCircuitKey(e.modelSnapshot(), modelName))
}

// RunExtensions is constructed exactly once for a run. State must describe the
// immutable resources used by both Tools and Handlers; it enters the execution
// contract and checkpoint. Cleanup runs after all tracked execution has joined.
type RunExtensions struct {
	MCP            *mcp.Lease
	MCPExposure    string
	MCPOrigin      string
	MCPHostRestore bool
	Tools          []tool.BaseTool
	Handlers       []adk.ChatModelAgentMiddleware
	// InstructionAppend is pinned by State and added to this run's native
	// DeepAgent instruction. It contains only host-selected descriptive data.
	InstructionAppend string
	// ForegroundInstructionAppend is added only to the lead (foreground) agent,
	// never to delegated subagents.
	ForegroundInstructionAppend string
	// SkillNames and SkillFactory narrow an immutable parent skill snapshot for
	// a role. Returned handlers replace, rather than append to, parent handlers.
	SkillNames   []string
	SkillFactory func(context.Context, []string) ([]adk.ChatModelAgentMiddleware, []tool.BaseTool, error)
	// RoleSkillTool binds an isolated subset without constructing legacy middleware.
	RoleSkillTool func([]string) (tool.BaseTool, error)
	// ModelToolFactory reconstructs model-dependent host tools (for example
	// view_image) from the same run resources. Role policy still filters them.
	ModelToolFactory func(context.Context, string) ([]tool.BaseTool, error)
	// RoleToolFactory creates capabilities for the actual role invocation. A
	// child never receives a parent's closures for managing background tasks.
	RoleToolFactory func(context.Context) ([]tool.BaseTool, error)
	// ModelHandlerFactory builds middleware that makes its own model calls,
	// such as summarization or memory extraction. The supplied model is tracked
	// by the same I/O lifecycle and durable budget as the main agent. It must
	// be used instead of an unwrapped provider model for those calls.
	ModelHandlerFactory func(context.Context, model.BaseModel[*schema.Message]) ([]adk.ChatModelAgentMiddleware, error)
	// BindToolModel supplies root tools with the private, metered session model
	// before execution starts. Binding does not dispatch a model call.
	BindToolModel func(model.BaseModel[*schema.Message])
	// PostRunFactory receives the same tracked model for one root-agent final
	// answer. The callback runs before I/O join and terminal transaction. Its
	// boolean reports whether the shared root has room for an optional call.
	PostRunFactory func(context.Context, model.BaseModel[*schema.Message]) (func(context.Context, string, bool) error, error)
	Cleanup        func() error
	State          json.RawMessage
}

var _ harness.Engine = (*Engine)(nil)

// DurableExecutions lets the neutral runtime enable its persistent execution
// lifecycle only when the engine has authoritative shared budget storage.
func (e *Engine) DurableExecutions() bool { return e.config.BudgetLedger != nil }

func New(ctx context.Context, config Config) (*Engine, error) {
	if err := config.PermissionMode.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", harness.ErrInvalidInput, err)
	}
	if err := config.PermissionRules.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", harness.ErrInvalidInput, err)
	}
	config.PermissionRules = slices.Clone(config.PermissionRules)
	if err := config.ToolPolicy.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", harness.ErrInvalidInput, err)
	}
	if err := validateBudget(config.Budget); err != nil {
		return nil, err
	}
	var err error
	config.Compaction, err = normalizeCompaction(config.Compaction)
	if err != nil {
		return nil, err
	}
	if config.MaxIterations < 0 {
		return nil, errors.New("max iterations must not be negative; 0 disables the limit")
	}
	if config.SessionStore == nil {
		config.SessionStore = einosession.NewInMemoryStore[*schema.Message](nil)
	}
	if config.CheckpointStore == nil {
		config.CheckpointStore = &memoryCheckpoints{items: make(map[string][]byte)}
	}
	if err := network.Validate(config.Network); err != nil {
		return nil, err
	}
	config.Network = network.Clone(config.Network)
	config.Tools = append([]tool.BaseTool(nil), config.Tools...)
	if config.ToolPolicy.Allowlist != nil {
		config.ToolPolicy.Allowlist = append([]string{}, config.ToolPolicy.Allowlist...)
	}
	if config.ToolPolicy.Denylist != nil {
		config.ToolPolicy.Denylist = append([]string{}, config.ToolPolicy.Denylist...)
	}
	config.Handlers = append([]adk.ChatModelAgentMiddleware(nil), config.Handlers...)
	config.Media.AudioModels = append([]string(nil), config.Media.AudioModels...)
	config.Media.VisionModels = append([]string(nil), config.Media.VisionModels...)
	config.Media.ImageGenerationModels = append([]string(nil), config.Media.ImageGenerationModels...)
	config.ContextWindows = maps.Clone(config.ContextWindows)
	config.ModelRoutes = maps.Clone(config.ModelRoutes)
	if config.ChatModel == nil {
		if err := harness.ValidateModelAPIOptions(config.Provider, config.API, config.OutputTokenParameter); err != nil {
			return nil, err
		}
	}
	config.API = contractModelAPI(config.API)
	for name, route := range config.ModelRoutes {
		if err := harness.ValidateModelAPIOptions(route.Provider, route.API, route.OutputTokenParameter); err != nil {
			return nil, err
		}
		route.API = contractModelAPI(route.API)
		config.ModelRoutes[name] = route
		if _, err := harness.ResolveOutputTokenParameter(route.Provider, route.BaseURL, route.OutputTokenParameter); err != nil {
			return nil, err
		}
	}
	for _, name := range config.Media.AudioModels {
		provider, api := config.Provider, config.API
		if route, ok := config.ModelRoutes[name]; ok {
			provider, api = route.Provider, route.API
		}
		if err := harness.ValidateAudioInput(provider, api, true); err != nil {
			return nil, fmt.Errorf("model %q: %w", name, err)
		}
	}
	for _, name := range config.Media.ImageGenerationModels {
		provider, api := config.Provider, config.API
		if route, ok := config.ModelRoutes[name]; ok {
			provider, api = route.Provider, route.API
		}
		if err := harness.ValidateImageGeneration(provider, api, true); err != nil {
			return nil, fmt.Errorf("model %q: %w", name, err)
		}
	}
	config.ModelOutputLimits = maps.Clone(config.ModelOutputLimits)
	for name, output := range config.ModelOutputLimits {
		if err := output.Validate(); err != nil {
			return nil, fmt.Errorf("model %q: %w", name, err)
		}
	}
	config.ModelThinking = maps.Clone(config.ModelThinking)
	for name, thinking := range config.ModelThinking {
		provider := config.Provider
		if route, ok := config.ModelRoutes[name]; ok {
			provider = route.Provider
		}
		if err := thinking.Validate(provider, config.ModelReasoningEfforts[name]); err != nil {
			return nil, fmt.Errorf("model %q: %w", name, err)
		}
		if thinking.Parameter == "" {
			delete(config.ModelThinking, name)
		}
	}
	config.ModelReasoningEfforts = maps.Clone(config.ModelReasoningEfforts)
	for name, efforts := range config.ModelReasoningEfforts {
		provider := config.Provider
		if route, ok := config.ModelRoutes[name]; ok {
			provider = route.Provider
		}
		if err := harness.ValidateReasoningEfforts(provider, efforts); err != nil {
			return nil, err
		}
		config.ModelReasoningEfforts[name] = append([]string(nil), efforts...)
	}
	config.Models = append([]harness.ConfigValue(nil), config.Models...)
	for name, size := range config.ContextWindows {
		if name == "" || size <= 0 {
			return nil, fmt.Errorf("%w: invalid context window for model %q", harness.ErrInvalidInput, name)
		}
	}
	chatModel := config.ChatModel
	if chatModel == nil {
		var err error
		chatModel, err = newModel(ctx, config, config.Model)
		if err != nil {
			return nil, err
		}
	} else {
		// SDK-injected models must follow the same transport contract even
		// when Eino invokes its synchronous middleware endpoint.
		chatModel = &outputTokenModel{inner: chatModel, provider: "injected"}
	}
	var roles *agents.Registry
	// New runs always use host-owned role admission, including deployments that
	// omit the optional YAML section. Archived checkpoints without a catalog
	// still reconstruct their original native graph via WithRoleCatalog(nil).
	if config.Subagents == nil {
		config.Subagents = &harness.SubagentsConfig{}
	}
	if config.Subagents != nil {
		data, err := json.Marshal(config.Subagents)
		if err != nil {
			return nil, err
		}
		var pinned harness.SubagentsConfig
		if err = json.Unmarshal(data, &pinned); err != nil {
			return nil, err
		}
		agents.DiscardLegacyTurnLimits(&pinned)
		config.Subagents = &pinned
		models := map[string]bool{config.Model: true}
		for _, choice := range config.Models {
			models[choice.Value] = true
		}
		for name := range config.ModelRoutes {
			models[name] = true
		}
		roles, err = agents.New(pinned, models)
		if err != nil {
			return nil, err
		}
		providers := map[string]string{config.Model: config.Provider}
		for _, choice := range config.Models {
			providers[choice.Value] = config.Provider
		}
		if config.ChatModel != nil {
			providers[config.Model] = "injected"
		}
		for name, route := range config.ModelRoutes {
			providers[name] = route.Provider
		}
		if err = pinned.ValidateModelOptions(providers); err != nil {
			return nil, err
		}
		if pinned.Enabled != nil && !*pinned.Enabled {
			config.DisableSubAgent = true
		}
		if config.Delegations == nil {
			config.Delegations, err = agents.NewController(nil)
			if err != nil {
				return nil, err
			}
		}
	}
	return &Engine{config: config, model: chatModel, roles: roles, models: &atomic.Pointer[ModelCatalog]{}, breaker: circuitbreaker.New(circuitbreaker.Config{})}, nil
}

// CheckpointID identifies a run's native execution checkpoint. Ordinary next
// prompts start a new turn; resuming an interrupted execution is explicit.
func CheckpointID(runID string) string { return "harness/turn/v1/" + runID }

func (e *Engine) Run(ctx context.Context, req harness.RunRequest, events harness.EventHandler, permissions harness.PermissionHandler) (harness.RunResult, error) {
	return e.execute(ctx, req, "", events, permissions)
}

// Resume continues a known Eino checkpoint; req.Input is not silently appended
// to suspended tool execution. The caller must bind checkpointID to its session.
func (e *Engine) Resume(ctx context.Context, req harness.RunRequest, checkpointID string, events harness.EventHandler, permissions harness.PermissionHandler) (harness.RunResult, error) {
	if checkpointID == "" {
		return harness.RunResult{}, errors.New("checkpoint ID is required")
	}
	return e.execute(ctx, req, checkpointID, events, permissions)
}

func (e *Engine) execute(ctx context.Context, req harness.RunRequest, resumeID string, events harness.EventHandler, permissions harness.PermissionHandler) (result harness.RunResult, returnErr error) {
	if req.Session.ID == "" || req.RunID == "" {
		return harness.RunResult{}, errors.New("session ID and run ID are required")
	}
	ctx, runSpan := telemetry.StartSpan(ctx, "deerflow.run", telemetry.SpanKindInternal,
		telemetry.String("session.id", req.Session.ID),
		telemetry.String("run.id", req.RunID),
		telemetry.String("langfuse.session.id", req.Session.ID),
		telemetry.Bool("deerflow.resume", resumeID != ""),
	)
	defer func() {
		if runSpan != nil {
			runSpan.SetAttrs(
				telemetry.String("deerflow.stop_reason", result.StopReason),
				telemetry.String("deerflow.limit", result.Limit),
			)
			if returnErr != nil {
				runSpan.SetError(returnErr)
			}
			runSpan.End()
		}
	}()
	source, err := executionInputSource(ctx, req)
	if err != nil {
		return harness.RunResult{}, err
	}
	callerCtx := ctx
	var postRunAvailable, postRunInvoked bool
	defer func() {
		// Budget termination is normalized by later defers. Decide only after
		// that normalization and after all persistence/cleanup errors are known.
		result.OptionalPostRunSkipped = returnErr == nil && callerCtx.Err() == nil && postRunAvailable && !postRunInvoked &&
			result.StopReason != "waiting_input" && result.StopReason != "cancelled"
	}()
	defer func() {
		// A root admission gate may win the race with the cancellation monitor.
		// Confirm the exact durable root stop after every cleanup defer, and
		// normalize only a completely safe error chain.
		if e.config.BudgetLedger == nil || !errors.Is(returnErr, harness.ErrTaskTreeStopped) {
			return
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(callerCtx), 5*time.Second)
		defer cancel()
		stopped := e.config.BudgetLedger.TaskTreeRootStopped(cleanup, req.RootBudgetID)
		if errors.Is(stopped, harness.ErrTaskTreeStopped) {
			result.StopReason = "cancelled"
			if recoverableRoleTimeout(withoutRoleStop(returnErr)) {
				returnErr = nil
			}
		} else if stopped != nil {
			returnErr = errors.Join(returnErr, stopped)
		}
	}()
	defer func() {
		// Run last, after resource, event, checkpoint and budget cleanup. Only
		// the original private recipient can report an ordinary role failure.
		if source != nil && executionHooks(callerCtx).InputSource.RoleContext != nil && callerCtx.Err() == nil && result.Limit == "" && result.StopReason != "cancelled" && recoverableRoleCause(returnErr) {
			returnErr = &interaction.RoleContinuationFailure{Cause: returnErr}
		}
	}()
	budget, err := e.newBudget(ctx, req)
	if err != nil {
		return harness.RunResult{}, err
	}
	var pendingCheckpoints *checkedCheckpoints
	// Registered first, so checkpoint mutations commit after every execution,
	// I/O, resource-cleanup and terminal budget-event defer has succeeded.
	defer func() {
		if pendingCheckpoints != nil && returnErr == nil {
			if err := pendingCheckpoints.commit(context.WithoutCancel(ctx), result.StopReason != "cancelled"); err != nil {
				returnErr = &harness.CheckpointCommitError{Cause: err}
			}
		}
	}()
	if e.config.Budget.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeoutCause(ctx, budget.remainingTime(), &budgetError{resource: "time"})
		defer cancel()
	}
	sink := &eventSink{request: req, callback: events, active: make(map[string]string), finished: make(map[string]bool)}
	defer func() {
		limit := budget.failure()
		if limit == nil {
			_ = errors.As(context.Cause(ctx), &limit)
		}
		if limit == nil {
			var shared *durablebudget.LimitError
			if errors.As(context.Cause(ctx), &shared) && !shared.Temporary {
				limit = &budgetError{resource: shared.Resource}
			}
		}
		if limit == nil {
			return
		}
		budget.mu.Lock()
		budget.fail(limit.resource)
		budget.mu.Unlock()
		result.StopReason, result.Limit = limit.stopReason(), limit.resource
		returnErr = withoutBudgetTermination(returnErr)
		if err := sink.emit(context.WithoutCancel(ctx), harness.RunEvent{Kind: "budget_exhausted", Text: limit.Error()}); err != nil {
			returnErr = errors.Join(returnErr, err)
		}
	}()
	var savedCheckpoint *checkpointEnvelope
	if resumeID != "" {
		var err error
		savedCheckpoint, err = loadCheckpointEnvelope(ctx, e.config.CheckpointStore, resumeID)
		if err != nil {
			return harness.RunResult{}, err
		}
		if hooks := executionHooks(ctx); hooks != nil {
			pinned := *hooks
			pinned.TaskWaitsEnabled = hooks.TaskWaitsEnabled && savedCheckpoint.TaskWaitsEnabled
			ctx = WithExecutionHooks(ctx, pinned)
		}
		if !sameExecutionSource(source, savedCheckpoint.InputSource) {
			return harness.RunResult{}, fmt.Errorf("%w: checkpoint input source changed", harness.ErrInvalidInput)
		}
		if req.Session.Team == nil && req.Session.Role == "" {
			e, err = e.WithRoleCatalog(savedCheckpoint.Roles)
		}
		if err != nil {
			return harness.RunResult{}, err
		}
		if budget.ledger != nil {
			if savedCheckpoint.Ledger == nil {
				return harness.RunResult{}, fmt.Errorf("%w: a local checkpoint cannot authorize durable quota", harness.ErrInvalidInput)
			}
			identity, identityErr := budget.durableIdentity(ctx)
			if identityErr != nil {
				return harness.RunResult{}, identityErr
			}
			if identity.RootBudgetID != savedCheckpoint.Ledger.RootBudgetID || identity.PolicyHash != savedCheckpoint.Ledger.PolicyHash || identity.Revision < savedCheckpoint.Ledger.Revision {
				return harness.RunResult{}, durablebudget.ErrConflict
			}
		} else {
			if savedCheckpoint.Budget == nil {
				return harness.RunResult{}, fmt.Errorf("%w: durable checkpoint requires its ledger", harness.ErrInvalidInput)
			}
			if err := budget.restore(*savedCheckpoint.Budget); err != nil {
				return harness.RunResult{}, err
			}
		}
		if e.config.Budget.Timeout > 0 {
			// Loading is bounded by this invocation's deadline; after restoration
			// tighten it to the unspent time of the complete logical execution.
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeoutCause(ctx, budget.remainingTime(), &budgetError{resource: "time"})
			defer cancel()
		}
	}
	if savedCheckpoint == nil && source != nil {
		var catalog *agents.Catalog
		if raw := executionHooks(ctx).InputSource.RoleCatalog; len(raw) > 0 {
			if err := json.Unmarshal(raw, &catalog); err != nil {
				return harness.RunResult{}, err
			}
		}
		e, err = e.WithRoleCatalog(catalog)
		if err != nil {
			return harness.RunResult{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return harness.RunResult{StopReason: "cancelled"}, nil
	}
	catalog, err := e.RoleCatalog()
	if err != nil {
		return harness.RunResult{}, err
	}
	ctx = context.WithValue(ctx, roleCatalogKey{}, pinnedRoleCatalog{catalog})
	// The native cancel controller cancels models/tools while the Runner's outer
	// context remains live long enough to commit cancellation and its checkpoint.
	execCtx, closeExecution := context.WithCancel(context.WithoutCancel(ctx))
	defer closeExecution()
	ioLifecycle := newRunIO(ctx)
	// Assigned before starting the loop or any model/tool work.
	stopLoop := func() {}
	requestCancel := func() {
		if sink.failure() != nil {
			ioLifecycle.stop()
			return
		}
		stopLoop()
		// TurnLoop dispatches native cancellation asynchronously. Cancelling the
		// provider first can turn this into an ordinary model error before Eino
		// captures its checkpoint. The native loop stops first; closeAndWait
		// below then cancels and joins any remaining provider/tool cleanup.
	}
	// A failed event write invalidates this attempt's durability. Abort actual
	// I/O and drain the graph as a failed attempt; requesting a new resumable
	// native cancellation checkpoint here would race other child event writers
	// and cannot produce a publishable checkpoint after this storage failure.
	// emit invokes this callback under its lock, so it must not inspect sink.
	sink.cancel = ioLifecycle.stop
	var pinned json.RawMessage
	var savedContract string
	if savedCheckpoint != nil {
		pinned = savedCheckpoint.Extension
		savedContract = savedCheckpoint.interruptedContract()
	} else if source != nil {
		pinned = executionHooks(ctx).InputSource.PinnedExtension
	}
	prepareCtx, prepareReq := ctx, req
	var selectedRoles []*agents.Spec
	if source != nil && executionHooks(ctx).InputSource.RoleContext != nil {
		role := executionHooks(ctx).InputSource.RoleContext.Invocation
		prepareReq.Session.Model = role.Spec.Model
		prepareCtx = context.WithValue(prepareCtx, rolePlacementKey{}, RolePlacement{ParentID: role.ParentID, Depth: role.Depth})
		prepareCtx = context.WithValue(prepareCtx, resumedRoleIdentityKey{}, role.ID)
		selectedRoles = []*agents.Spec{&role.Spec}
	}
	liveCtx := prepareCtx
	_, liveQuestions := interaction.UserInput(liveCtx)
	legacyQuestions := false
	if savedCheckpoint != nil {
		switch enabled := savedCheckpoint.UserInputEnabled; {
		case enabled == nil:
			legacyQuestions = liveQuestions && len(selectedRoles) == 0
			prepareCtx = interaction.WithUserInput(liveCtx, nil)
		case !*enabled:
			prepareCtx = interaction.WithUserInput(liveCtx, nil)
		case !liveQuestions:
			return harness.RunResult{}, fmt.Errorf("%w: this checkpoint requires a client with question forms", harness.ErrInvalidInput)
		}
	}
	prepare := func(ctx context.Context) (*PreparedAttempt, error) {
		return e.prepareAgent(ctx, prepareReq, "deerflow", pinned, savedContract, budget, sink, ioLifecycle, permissions, selectedRoles...)
	}
	prepared, err := prepare(prepareCtx)
	if err == nil && legacyQuestions {
		if savedContract != "" && savedContract != prepared.Contract && !slices.Contains(prepared.resumeContracts, savedContract) {
			if err = prepared.closeResources(); err == nil {
				prepared, err = prepare(liveCtx)
			}
		}
	}
	if prepared != nil {
		defer func() { returnErr = errors.Join(returnErr, prepared.closeResources()) }()
	}
	defer ioLifecycle.closeAndWait()
	if err != nil {
		return harness.RunResult{}, err
	}
	result = harness.RunResult{StopReason: "end_turn"}
	var runErr error
	var lastRootAnswer string
	var continuingRootAnswer bool
	var lastRootUsage *harness.Usage
	var bindings []ExecutionInterruptBinding
	var waits []interaction.TaskWaitBinding
	captureInterrupt := func(contexts []*adk.InterruptCtx) error {
		hooks := executionHooks(ctx)
		if hooks == nil || hooks.Broker == nil || hooks.StageCheckpoint == nil {
			return errors.New("execution interrupt requires trusted runtime hooks")
		}
		captured, capturedWaits, err := collectExecutionInterrupts(contexts, hooks.TaskWaitsEnabled)
		if err != nil {
			return err
		}
		if len(bindings) > 0 || len(waits) > 0 {
			old, _ := json.Marshal([]any{bindings, waits})
			fresh, _ := json.Marshal([]any{captured, capturedWaits})
			if string(old) != string(fresh) {
				return errors.New("native interruption targets changed during suspension")
			}
		}
		bindings = captured
		waits = capturedWaits
		result.StopReason = "waiting_input"
		return nil
	}
	loop, checkpoints, err := e.turnLoop(ctx, req, resumeID, prepared.Contract, prepared.resumeContracts, prepared.State, budget, savedCheckpoint, prepared.Agent, func(iter *adk.AsyncIterator[*adk.AgentEvent]) error {
		for {
			event, ok := iter.Next()
			if !ok {
				break
			}
			if event == nil {
				continue
			}
			if event.Action != nil && event.Action.Interrupted != nil {
				if err := captureInterrupt(event.Action.Interrupted.InterruptContexts); err != nil {
					runErr = errors.Join(runErr, err)
				}
			}
			if event.Err != nil {
				if modelWillContinue(event.Err) {
					continue
				}
				var cancelled *adk.CancelError
				switch {
				case errors.As(event.Err, &cancelled), errors.Is(event.Err, context.Canceled), errors.Is(event.Err, adk.ErrStreamCanceled):
					result.StopReason = "cancelled"
				case errors.Is(event.Err, adk.ErrExceedMaxIterations):
					result.StopReason = "max_turn_requests"
					result.Limit = "iterations"
					if err := sink.emit(context.WithoutCancel(execCtx), harness.RunEvent{Kind: "budget_exhausted", Text: "The agent reached its configured model/tool iteration limit. Send a follow-up message to continue from the existing results. Set local_acp.max_iterations to 0 (or --max-iterations=0) to remove the limit."}); err != nil {
						runErr = errors.Join(runErr, err)
					}
				}
				runErr = errors.Join(runErr, withoutNativeTermination(event.Err))
			}
			if event.Output != nil && event.Output.MessageOutput != nil {
				observed, err := consumeMessage(execCtx, event.Output.MessageOutput, sink, &result, event.AgentName)
				if event.AgentName == "deerflow" && observed.assistant {
					if continuingRootAnswer {
						lastRootAnswer += observed.text
					} else {
						lastRootAnswer = observed.text
					}
					continuingRootAnswer = observed.continued
					lastRootUsage = observed.usage
					if observed.toolCalls {
						lastRootAnswer = ""
					}
				}
				if event.AgentName == "deerflow" && observed.planSeen {
					if err := sink.emit(execCtx, harness.RunEvent{Kind: "plan_update", Plan: observed.plan}); err != nil {
						runErr = errors.Join(runErr, withoutNativeTermination(err))
						requestCancel()
					}
				}
				if err != nil {
					var exhausted *outputContinuationError
					remaining, outputOnly := removeErrorLeaves(err, func(err error) bool { _, ok := err.(*outputContinuationError); return ok })
					if event.AgentName != "" && event.AgentName != "deerflow" && outputOnly && remaining == nil {
						// The role wrapper reports this as a failed task result after
						// joining its work. The parent can finish with other evidence.
						result.StopReason = "end_turn"
						continue
					}
					runErr = errors.Join(runErr, withoutNativeTermination(err))
					if !errors.As(err, &exhausted) || remaining != nil {
						requestCancel()
					}
				}
			}
		}
		return runErr
	})
	if err != nil {
		return harness.RunResult{}, err
	}
	checkpoints.userInput = prepared.userInput
	pendingCheckpoints = checkpoints
	stopLoop = func() { loop.Stop(adk.WithImmediate()) }
	done := make(chan struct{})
	monitorDone := make(chan struct{})
	go func() {
		defer close(monitorDone)
		select {
		case <-ctx.Done():
			requestCancel()
		case <-done:
		}
	}()
	defer func() { close(done); <-monitorDone }()
	loop.Run(execCtx)
	exit := loop.Wait()
	exitErr := exit.ExitReason
	var interrupt *adk.InterruptError
	if errors.As(exitErr, &interrupt) {
		if err := captureInterrupt(interrupt.InterruptContexts); err != nil {
			runErr = errors.Join(runErr, err)
		} else {
			exitErr, _ = removeErrorLeaves(exitErr, func(leaf error) bool { _, ok := leaf.(*adk.InterruptError); return ok })
		}
	}
	checkpoints.setInterrupts(bindings, waits)
	runErr = errors.Join(runErr, withoutNativeTermination(exitErr), exit.CheckpointErr, checkpoints.failure())
	// Admission and checkpoint validation can fail before the first agent event.
	// Preserve the native cause for diagnostics and the SDK sentinel for callers.
	if errors.Is(runErr, adk.ErrSessionBusy) {
		runErr = errors.Join(runErr, harness.ErrBusy)
	}
	if errors.Is(runErr, adk.ErrCheckpointStale) {
		runErr = errors.Join(runErr, harness.ErrExecutionUnresumable)
	}
	var stalled *noProgressError
	if errors.As(runErr, &stalled) {
		result.Limit = "no_progress"
		runErr = errors.Join(runErr, sink.emit(context.WithoutCancel(ctx), harness.RunEvent{Kind: "no_progress", Text: "\n\n" + stalled.Error()}))
	}
	var outputLimit *outputContinuationError
	if errors.As(runErr, &outputLimit) {
		result.StopReason = "max_tokens"
		result.Limit = "output_tokens"
		runErr, _ = removeErrorLeaves(runErr, func(err error) bool { _, ok := err.(*outputContinuationError); return ok })
		runErr = errors.Join(runErr, sink.emit(context.WithoutCancel(ctx), harness.RunEvent{Kind: "output_limit", Text: "\n\n" + outputLimit.Error()}))
	}
	postRunAvailable = prepared.postRun != nil
	if runErr == nil && result.StopReason == "end_turn" && ctx.Err() == nil && lastRootAnswer != "" && prepared.postRun != nil {
		postRunInvoked = true
		runErr = errors.Join(runErr, prepared.postRun(ctx, lastRootAnswer, budget.canOptionalModelCall(ctx, 2048)))
	}
	ioLifecycle.closeAndWait()
	runErr = errors.Join(runErr, ioLifecycle.failure())
	snap := e.modelSnapshot()
	selectedModel := req.Session.Model
	if selectedModel == "" {
		selectedModel = snap.Model
	}
	size := snap.ContextWindows[selectedModel]
	if captured, ok := prepared.contextCapture.snapshot(); ok && captured.effectiveWindow > 0 {
		size = captured.effectiveWindow
	}
	if size > 0 && lastRootUsage != nil {
		used := lastRootUsage.InputTokens + lastRootUsage.OutputTokens
		contextUsage := &harness.ContextUsage{Size: int64(size), Used: used}
		if captured, ok := prepared.contextCapture.snapshot(); ok {
			breakdown := captured.breakdown
			contextUsage.CompactionThreshold = captured.compactionThreshold
			contextUsage.OutputReserve = captured.outputReserve
			contextUsage.EstimateScale = captured.estimateScale
			contextUsage.Breakdown = &breakdown
		}
		runErr = errors.Join(runErr, sink.emit(context.WithoutCancel(ctx), harness.RunEvent{Kind: "context_usage", ContextUsage: contextUsage}))
	}
	if err := sink.closeOpen(execCtx); err != nil {
		runErr = errors.Join(runErr, err)
	}
	if err := sink.failure(); err != nil {
		return result, errors.Join(runErr, err)
	}
	if ctx.Err() != nil {
		result.StopReason = "cancelled"
	}
	return result, runErr
}

func withoutNativeTermination(err error) error {
	remaining, _ := removeErrorLeaves(err, func(leaf error) bool {
		_, cancelled := leaf.(*adk.CancelError)
		return cancelled || leaf == context.Canceled || leaf == adk.ErrStreamCanceled || leaf == adk.ErrExceedMaxIterations
	})
	return remaining
}

func (e *Engine) input(ctx context.Context, req harness.RunRequest) ([]*schema.Message, error) {
	if hooks := executionHooks(ctx); hooks != nil && hooks.InputSource != nil {
		return notificationInput(ctx, req)
	}
	for _, message := range append(append([]harness.Message(nil), req.History...), harness.Message{Content: req.Input}) {
		for _, part := range message.Content {
			if part.Asset != nil && part.Asset.SessionID != req.Session.ID {
				return nil, fmt.Errorf("%w: asset belongs to another session", harness.ErrPermissionDenied)
			}
		}
	}
	stored, err := e.config.SessionStore.LoadEvents(ctx, req.Session.ID, &adk.LoadSessionEventsRequest{Limit: 1})
	if err != nil {
		return nil, fmt.Errorf("load session: %w", err)
	}
	var messages []*schema.Message
	// Runner reconstructs its own complete tool history. Business history is only
	// a bootstrap for an empty native session, never appended a second time.
	if stored == nil || len(stored.Events) == 0 {
		for _, historical := range req.History {
			if historical.Role != "user" && historical.Role != "assistant" {
				return nil, fmt.Errorf("unsupported history role %q", historical.Role)
			}
			m, err := convertContent(schema.RoleType(historical.Role), historical.Content)
			if err != nil {
				return nil, err
			}
			messages = append(messages, m)
		}
	}
	message, err := convertContent(schema.User, req.Input)
	if err != nil {
		return nil, err
	}
	return append(messages, message), nil
}

type consumedMessage struct {
	assistant bool
	continued bool
	toolCalls bool
	text      string
	usage     *harness.Usage
	plan      []harness.PlanEntry
	planSeen  bool
}

// Eino's built-in write_todos returns a localized sentence followed by the
// complete JSON TODO array. Parse only that trusted tool result after it runs;
// a model-requested tool call alone does not establish an updated plan.
func planFromTodoResult(output string) ([]harness.PlanEntry, bool) {
	start := strings.IndexByte(output, '[')
	if start < 0 {
		return nil, false
	}
	var todos []struct {
		Content string `json:"content"`
		Status  string `json:"status"`
	}
	if err := json.Unmarshal([]byte(output[start:]), &todos); err != nil {
		return nil, false
	}
	entries := make([]harness.PlanEntry, 0, len(todos))
	for _, todo := range todos {
		if strings.TrimSpace(todo.Content) == "" {
			continue
		}
		status := todo.Status
		if status != "in_progress" && status != "completed" {
			status = "pending"
		}
		entries = append(entries, harness.PlanEntry{Content: todo.Content, Status: status, Priority: "medium"})
	}
	return entries, true
}

func consumeMessage(ctx context.Context, variant *adk.MessageVariant, sink *eventSink, result *harness.RunResult, names ...string) (consumedMessage, error) {
	var observed consumedMessage
	previousStop := result.StopReason
	var agentName string
	if len(names) == 1 {
		agentName = names[0]
	}
	var toolCallID string
	consume := func(msg *schema.Message) error {
		if msg == nil {
			return nil
		}
		if (variant.Role == schema.Tool || msg.Role == schema.Tool) && msg.ToolCallID != "" {
			toolCallID = msg.ToolCallID
			if variant.ToolName == "write_todos" {
				observed.plan, observed.planSeen = planFromTodoResult(msg.Content)
			}
		}
		if outputConsolidated(msg) {
			observed.assistant, observed.text = true, msg.Content
			if msg.ResponseMeta != nil && msg.ResponseMeta.Usage != nil {
				u := msg.ResponseMeta.Usage
				observed.usage = &harness.Usage{
					InputTokens:     int64(u.PromptTokens),
					OutputTokens:    int64(u.CompletionTokens),
					TotalTokens:     int64(u.TotalTokens),
					CachedTokens:    int64(u.PromptTokenDetails.CachedTokens),
					ReasoningTokens: int64(u.CompletionTokensDetails.ReasoningTokens),
				}
			}
			return nil
		}
		if variant.Role == schema.Assistant || (variant.Role == "" && msg.Role == schema.Assistant) {
			observed.assistant = true
			observed.text += msg.Content
			observed.toolCalls = observed.toolCalls || len(msg.ToolCalls) > 0
			if msg.Content != "" {
				if err := sink.emit(ctx, harness.RunEvent{Kind: "text_delta", AgentName: agentName, Text: msg.Content}); err != nil {
					return err
				}
			}
			if msg.ReasoningContent != "" {
				if err := sink.emit(ctx, harness.RunEvent{Kind: "reasoning_delta", Text: msg.ReasoningContent}); err != nil {
					return err
				}
			}
			for _, part := range msg.AssistantGenMultiContent {
				switch part.Type {
				case schema.ChatMessagePartTypeText:
					if msg.Content == "" && part.Text != "" {
						observed.text += part.Text
						if err := sink.emit(ctx, harness.RunEvent{Kind: "text_delta", AgentName: agentName, Text: part.Text}); err != nil {
							return err
						}
					}
				}
			}
			if meta := msg.ResponseMeta; meta != nil {
				if u := meta.Usage; u != nil && (u.PromptTokens > 0 || u.CompletionTokens > 0) {
					if observed.usage == nil {
						observed.usage = &harness.Usage{}
					}
					observed.usage.InputTokens = max(observed.usage.InputTokens, int64(u.PromptTokens))
					observed.usage.OutputTokens = max(observed.usage.OutputTokens, int64(u.CompletionTokens))
					observed.usage.TotalTokens = max(observed.usage.TotalTokens, int64(u.TotalTokens))
					observed.usage.CachedTokens = max(observed.usage.CachedTokens, int64(u.PromptTokenDetails.CachedTokens))
					observed.usage.ReasoningTokens = max(observed.usage.ReasoningTokens, int64(u.CompletionTokensDetails.ReasoningTokens))
				}
				if agentName == "" || agentName == "deerflow" {
					if meta.FinishReason == "length" || meta.FinishReason == "max_tokens" {
						result.StopReason = "max_tokens"
					}
					if meta.FinishReason == "content_filter" || meta.FinishReason == "refusal" {
						result.StopReason = "refusal"
					}
				}
			}
		}
		return nil
	}
	if variant.IsStreaming && variant.MessageStream != nil {
		defer variant.MessageStream.Close()
		for {
			msg, err := variant.MessageStream.Recv()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				if modelWillContinue(err) {
					observed.continued = true
					result.StopReason = previousStop
					return observed, nil
				}
				return observed, err
			}
			if err := consume(msg); err != nil {
				return observed, err
			}
		}
	} else if err := consume(variant.Message); err != nil {
		return observed, err
	}
	if toolCallID != "" {
		if err := sink.emit(ctx, harness.RunEvent{Kind: "tool_end", ToolCallID: toolCallID, ToolName: variant.ToolName, Status: "completed"}); err != nil {
			return observed, err
		}
	}
	return observed, nil
}

// eventSink serializes concurrent tools and remembers transport failures. The
// caller continues draining the native iterator so cleanup finishes before Run.
type eventSink struct {
	mu          sync.Mutex
	request     harness.RunRequest
	callback    harness.EventHandler
	cancel      func()
	err         error
	active      map[string]string
	finished    map[string]bool
	outcomes    map[string]string
	delegations map[string]bool
}

func (s *eventSink) emit(ctx context.Context, event harness.RunEvent) error {
	event = maskToolEvent(event)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	if event.Kind == "tool_end" && s.delegations[event.ToolCallID] && (event.ToolName == "task" || event.ToolName == "task_wait" || (event.ToolName == "" && s.active[event.ToolCallID] == "")) {
		return nil
	}
	if event.Kind == "tool_start" {
		s.active[event.ToolCallID] = event.ToolName
	}
	if event.Kind == "tool_end" {
		if s.finished[event.ToolCallID] {
			return nil
		}
		delete(s.active, event.ToolCallID)
		s.finished[event.ToolCallID] = true
	}
	event.SessionID, event.RunID = s.request.Session.ID, s.request.RunID
	if s.callback != nil {
		if err := s.callback(ctx, event); err != nil {
			if err == interaction.ErrSteered && interaction.SteeringFenced(ctx) {
				return err
			}
			s.err = err
			if s.cancel != nil {
				s.cancel()
			}
			return err
		}
	}
	s.noteOutcome(event)
	return nil
}
func (s *eventSink) failure() error { s.mu.Lock(); defer s.mu.Unlock(); return s.err }

func (s *eventSink) closeOpen(ctx context.Context) error {
	s.mu.Lock()
	remaining := make(map[string]string, len(s.active))
	for id, name := range s.active {
		remaining[id] = name
	}
	s.mu.Unlock()
	for id, name := range remaining {
		if err := s.emit(ctx, harness.RunEvent{Kind: "tool_end", ToolCallID: id, ToolName: name, Status: "failed", Content: []harness.Content{{Type: "text", Text: "Tool execution ended before completion."}}}); err != nil {
			return err
		}
	}
	return nil
}

type memoryCheckpoints struct {
	mu    sync.Mutex
	items map[string][]byte
}

func (s *memoryCheckpoints) Get(_ context.Context, id string) ([]byte, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.items[id]
	return append([]byte(nil), p...), ok, nil
}
func (s *memoryCheckpoints) Set(_ context.Context, id string, p []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items[id] = append([]byte(nil), p...)
	return nil
}
func (s *memoryCheckpoints) Delete(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.items, id)
	return nil
}
