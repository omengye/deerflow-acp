package runtime

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/assets"
	"github.com/omengye/deerflow-acp/go-harness/internal/background"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/memory"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
	"github.com/omengye/deerflow-acp/go-harness/internal/session"
	"github.com/omengye/deerflow-acp/go-harness/internal/statusfeed"
)

type Service struct {
	StorageDomain   string
	TeamTools       []string
	TeamWebStatus   func() map[string]string
	CatalogMu       sync.RWMutex
	Status          *statusfeed.Feed
	CredentialVault *secrets.Vault
	Store           *Store
	Coordinator     *session.Coordinator
	Engine          harness.Engine
	Background      harness.BackgroundController
	// Installed by the durable native host. Called with a live root-session
	// admission fence to create a private, background-owned continuation.
	BackgroundContinuation func(context.Context, string, string, string) (harness.BackgroundTask, error)
	// Set by the host at construction; public requests cannot supply policy.
	ContinuationHostPolicy   string
	ContinuationHostPolicies map[int]string
	PermissionMode           harness.PermissionMode
	PermissionRules          harness.PermissionRuleSet
	Reviews                  *PermissionReviews
	// Optional host callbacks for the external ACP prompt reconciliation
	// extension. They receive the connection owner for the usual session fence.
	ExternalPromptPending          func(context.Context, string, string, string) (harness.ExternalPromptState, error)
	ExternalPromptAcknowledge      func(context.Context, string, string, string, string) error
	Model                          string
	Settings                       ConfigSettings
	modelState                     atomic.Pointer[ModelRuntimeState]
	continuationPolicies           atomic.Pointer[ContinuationPolicies]
	Resources                      SessionResources
	CheckExecutionResources        func(ctx context.Context, session harness.Session, extension json.RawMessage, resourceGeneration string) error
	BeforeResourceRelease          func(context.Context, string, string) error
	CheckContinuationResources     func(context.Context, *sql.Tx, background.Binding, BackgroundExecutionSpec) error
	ContinuationResourceGeneration func(context.Context, *sql.Tx, background.Binding, BackgroundExecutionSpec) (string, error)
	// Acquires live tool schemas before continuation quota/attempt admission.
	// Exactly one of notification ID or existing run ID is provided. Cleanup
	// belongs to the caller after all of this foreground invocation has joined.
	PrepareContinuationResources func(context.Context, string, string, string, string) (context.Context, func(), error)
	// SessionCleanup runs after a successful durable session purge while the
	// coordinator still holds its deletion fence.
	SessionCleanup            func(string) error
	Assets                    *assets.Store
	Media                     harness.MediaConfig
	Memory                    *memory.Store
	MemoryAsync               bool
	MemoryUserID              string
	MemoryGlobalID            string
	DailyProactiveLimits      budget.DailyLimits
	BusyClassifier            BusyClassifierFunc
	runQueue                  *runQueue
	mu                        sync.Mutex
	approvalCommandsRecovered atomic.Bool
	decisions                 map[permissionKey]permissionChoice
	sessionUpdates            map[string]*sessionUpdatesSubscription
}

func NewService(store *Store, engine harness.Engine, model string) *Service {
	s, _ := NewServiceWithRunQueue(store, engine, model, RunQueueConfig{MaxActiveRuns: 2})
	return s
}

// NewServiceWithRunQueue configures the process-wide foreground execution
// limit before sessions can be attached. Each service owns its own queue.
func NewServiceWithRunQueue(store *Store, engine harness.Engine, model string, cfg RunQueueConfig) (*Service, error) {
	queue, err := newRunQueue(cfg)
	if err != nil {
		return nil, err
	}
	return &Service{Store: store, Engine: engine, Model: model, Coordinator: session.NewCoordinator(), runQueue: queue}, nil
}

// ModelRuntimeState holds hot-reloadable default model, options, thinking, and media capabilities.
type ModelRuntimeState struct {
	DefaultModel          string
	Models                []harness.ConfigValue
	ModelReasoningEfforts map[string][]string
	ModelThinking         map[string]harness.ThinkingConfig
	Media                 harness.MediaConfig
}

// ContinuationPolicies holds atomic background continuation hashes updated during live model reloads.
type ContinuationPolicies struct {
	Policy    string
	ByVersion map[int]string
	// Superseded holds hashes replaced by earlier live model reloads in this
	// process, keyed by continuationPolicyKey. A reload only changes model
	// settings, so these differ from the current hashes only in model
	// identity; accepting them keeps work admitted before the reload running
	// (on the reloaded catalog) instead of stranding it.
	Superseded map[string]struct{}
}

// continuationPolicyKey scopes a superseded hash to the spec version it was
// effective for; version 0 is the default used when ByVersion has no entry.
func continuationPolicyKey(version int, policy string) string {
	return strconv.Itoa(version) + ":" + policy
}

func (s *Service) currentModels() ModelRuntimeState {
	if state := s.modelState.Load(); state != nil {
		return *state
	}
	return ModelRuntimeState{
		DefaultModel:          s.Model,
		Models:                s.Settings.Models,
		ModelReasoningEfforts: s.Settings.ModelReasoningEfforts,
		ModelThinking:         s.Settings.ModelThinking,
		Media:                 s.Media,
	}
}

// CurrentMedia returns the active media capabilities snapshot for live tool construction.
func (s *Service) CurrentMedia() harness.MediaConfig {
	return s.currentModels().Media
}

// ReloadModels atomically swaps the runtime model metadata snapshot used for new sessions and options.
func (s *Service) ReloadModels(next ModelRuntimeState) {
	efforts := make(map[string][]string, len(next.ModelReasoningEfforts))
	for key, items := range next.ModelReasoningEfforts {
		efforts[key] = slices.Clone(items)
	}
	cloned := ModelRuntimeState{
		DefaultModel:          next.DefaultModel,
		Models:                slices.Clone(next.Models),
		ModelReasoningEfforts: efforts,
		ModelThinking:         maps.Clone(next.ModelThinking),
		Media: harness.MediaConfig{
			AudioModels:           slices.Clone(next.Media.AudioModels),
			VisionModels:          slices.Clone(next.Media.VisionModels),
			ImageGenerationModels: slices.Clone(next.Media.ImageGenerationModels),
		},
	}
	s.modelState.Store(&cloned)
}

// SetContinuationPolicies atomically updates background continuation policy hashes.
// Hashes replaced by this call stay accepted for the life of the process.
// Callers serialize updates (startup, then reloads under the client's manage
// lock), so the load-then-store below cannot lose a concurrent update.
func (s *Service) SetContinuationPolicies(policy string, byVersion map[int]string) {
	cloned := ContinuationPolicies{
		Policy:     policy,
		ByVersion:  maps.Clone(byVersion),
		Superseded: map[string]struct{}{},
	}
	if previous := s.continuationPolicies.Load(); previous != nil {
		maps.Copy(cloned.Superseded, previous.Superseded)
		if previous.Policy != "" && previous.Policy != policy {
			cloned.Superseded[continuationPolicyKey(0, previous.Policy)] = struct{}{}
		}
		for version, old := range previous.ByVersion {
			if old != "" && old != byVersion[version] {
				cloned.Superseded[continuationPolicyKey(version, old)] = struct{}{}
			}
		}
	}
	s.continuationPolicies.Store(&cloned)
}

func (s *Service) NewSession(ctx context.Context, owner, cwd string, servers ...harness.MCPServer) (harness.Session, error) {
	return s.NewManagedSession(ctx, owner, cwd, nil, servers...)
}

func (s *Service) NewManagedSession(ctx context.Context, owner, cwd string, managed *harness.TeamBinding, servers ...harness.MCPServer) (harness.Session, error) {
	cwd, err := session.NormalizeWorkspace(cwd)
	if err != nil {
		return harness.Session{}, err
	}
	x, err := s.Store.CreateSession(ctx, cwd, s.currentModels().DefaultModel)
	if err != nil {
		return x, err
	}
	x.ApprovalMode = s.PermissionMode.DefaultApproval()
	x.Subagents = s.Settings.EnableSubagents && s.Settings.DefaultSubagents
	x.ConfigVersion = 1
	if managed != nil {
		x.Team = managed
		x.ApprovalMode = harness.ApprovalTeam
		x.Subagents = false
	}
	if err = s.Store.SaveConfig(ctx, x); err != nil {
		return x, errors.Join(err, s.discardNewSession(x.ID))
	}
	ctx, release, _, err := s.Coordinator.AttachAndBegin(ctx, x.ID, owner)
	if err != nil {
		return x, errors.Join(err, s.discardNewSession(x.ID))
	}
	err = s.bindResources(ctx, owner, x, servers)
	if err != nil {
		err = errors.Join(err, s.abandonBinding(owner, x.ID, release, true))
	} else {
		release()
	}
	return x, err
}

func (s *Service) Load(ctx context.Context, owner, id, cwd string, replay bool, emit harness.EventHandler, servers ...harness.MCPServer) (harness.Session, error) {
	return s.LoadTail(ctx, owner, id, cwd, replay, 0, emit, servers...)
}

// LoadIdleForBotChannel acquires a Bot topic for a bound channel runner. If an
// idle desktop connection holds the session, only that idle single-session
// binding is released first; an active foreground run is never interrupted.
func (s *Service) LoadIdleForBotChannel(ctx context.Context, owner, id, cwd string, replay bool, emit harness.EventHandler, servers ...harness.MCPServer) (harness.Session, error) {
	cleanup := func(cleanCtx context.Context, evictedOwner, sessionID string) error {
		s.clearDecisions(evictedOwner, sessionID)
		if err := joinSessionUpdates(cleanCtx, s.stopSessionUpdates(evictedOwner, sessionID)); err != nil {
			return err
		}
		if s.Resources != nil {
			if s.BeforeResourceRelease != nil {
				if err := s.BeforeResourceRelease(cleanCtx, evictedOwner, sessionID); err != nil {
					return err
				}
			}
			return s.Resources.Release(cleanCtx, evictedOwner, sessionID)
		}
		return nil
	}
	if _, err := s.Coordinator.ReleaseIdle(ctx, id, owner, cleanup); err != nil {
		return harness.Session{}, err
	}
	return s.LoadTail(ctx, owner, id, cwd, replay, 0, emit, servers...)
}

// NotifySessionChanged broadcasts a lightweight status refresh signal to any
// clients observing sessionID.
func (s *Service) NotifySessionChanged(sessionID string) {
	if s.Status != nil && sessionID != "" {
		s.Status.ExternalChanged(sessionID)
	}
}

func (s *Service) LoadTail(ctx context.Context, owner, id, cwd string, replay bool, tailTurns int, emit harness.EventHandler, servers ...harness.MCPServer) (harness.Session, error) {
	if err := s.Store.requireForegroundSession(ctx, id); err != nil {
		return harness.Session{}, err
	}
	x, err := s.Store.Session(ctx, id)
	if err != nil {
		return x, err
	}
	cwd, err = session.NormalizeWorkspace(cwd)
	if err != nil {
		return x, err
	}
	if !session.SameWorkspace(x.CWD, cwd) {
		return x, fmt.Errorf("%w: session workspace cannot be changed", harness.ErrInvalidInput)
	}
	ctx, release, fresh, err := s.Coordinator.AttachAndBegin(ctx, id, owner)
	if err != nil {
		return x, err
	}
	defer func() {
		if err != nil && fresh {
			_ = s.abandonBinding(owner, id, release)
		} else {
			release()
		}
	}()
	if err = s.bindResources(ctx, owner, x, servers); err != nil {
		return x, err
	}
	if err = s.recoverIdleExecution(ctx, id, ""); err != nil {
		return x, err
	}
	models := s.currentModels()
	invalidEffort := !harness.ReasoningEffortAllowed(models.ModelReasoningEfforts[x.Model], x.ReasoningEffort)
	invalidThinking := models.ModelThinking[x.Model].ValidateSelection(x.ThinkingMode, x.ReasoningEffort) != nil
	if invalidEffort && models.ModelThinking[x.Model].Parameter == "reasoning_effort" && x.ThinkingMode == "on" {
		invalidThinking = true
	}
	if x.Team == nil && (invalidEffort || invalidThinking) {
		if err = s.Store.requireNoWaitingExecution(ctx, id); err != nil {
			return x, err
		}
		if invalidEffort {
			x.ReasoningEffort = ""
		}
		if invalidThinking {
			x.ThinkingMode = ""
		}
		x.ConfigVersion++
		if err = s.Store.SaveConfig(ctx, x); err != nil {
			return x, err
		}
	}
	s.clearDecisions(owner, id)
	if replay {
		cursor, _, cursorErr := s.Store.initialHistoryCursor(ctx, id, tailTurns)
		if cursorErr != nil {
			return x, cursorErr
		}
		for cursor != "" {
			var page harness.EventPage
			page, err = s.Store.HistoryPage(ctx, id, cursor, 128)
			if err != nil {
				return x, err
			}
			for _, e := range page.Events {
				if emit != nil {
					err = emit(ctx, e)
					if err != nil {
						return x, err
					}
				}
			}
			cursor = page.NextCursor
		}
	}
	if err = s.Store.MarkOpen(ctx, id); err != nil {
		return x, err
	}
	return x, nil
}

type reservation struct {
	sessionID, owner string
	used             atomic.Bool
}
type reservationKey struct{}

// Admit must run in transport receive order, before asynchronous prompt dispatch.
func (s *Service) Admit(ctx context.Context, owner, id string) (context.Context, func(), error) {
	if err := s.Store.requireForegroundSession(ctx, id); err != nil {
		return nil, nil, err
	}
	ctx, release, err := s.Coordinator.Begin(ctx, id, owner)
	if err != nil {
		return nil, nil, err
	}
	return context.WithValue(ctx, reservationKey{}, &reservation{sessionID: id, owner: owner}), release, nil
}

func maskPromptInput(input []harness.Content) []harness.Content {
	if !secrets.Active() {
		return input
	}
	input = slices.Clone(input)
	for i, c := range input {
		input[i].Text = secrets.Mask(c.Text)
		input[i].Description = secrets.Mask(c.Description)
		input[i].Name = secrets.Mask(c.Name)
	}
	return input
}

func (s *Service) Run(ctx context.Context, owner, id string, input []harness.Content, emit harness.EventHandler, approve harness.PermissionHandler) (harness.RunResult, error) {
	return s.RunSubmitted(ctx, owner, id, input, emit, approve, nil)
}

type approvalCeilingKey struct{}

// WithApprovalCeiling bounds the effective approval mode for a single run
// without mutating the session's persisted desktop approval configuration.
func WithApprovalCeiling(ctx context.Context, ceiling string) context.Context {
	return WithBotChannelApproval(ctx, ceiling, "")
}

func WithBotChannelApproval(ctx context.Context, ceiling, scope string) context.Context {
	if prev, ok := ctx.Value(approvalCeilingKey{}).(harness.BotChannelPolicy); ok {
		ceiling = harness.LimitApproval(ceiling, prev.Ceiling)
		if prev.Scope != "" && scope != "" && scope != prev.Scope {
			ceiling = harness.ApprovalReadOnly
		}
		if scope == "" {
			scope = prev.Scope
		}
	}
	return context.WithValue(ctx, approvalCeilingKey{}, harness.BotChannelPolicy{Ceiling: ceiling, Scope: scope})
}

func (s *Service) RunSubmitted(ctx context.Context, owner, id string, input []harness.Content, emit harness.EventHandler, approve harness.PermissionHandler, submission *PromptSubmission) (result harness.RunResult, runErr error) {
	// A cancel can arrive immediately after admission, before input reaches SQL
	// or the engine. It still completes the original ACP prompt normally.
	defer func() {
		if cancellationOnly(runErr) {
			result.StopReason, runErr = "cancelled", nil
		}
	}()
	if r, ok := ctx.Value(reservationKey{}).(*reservation); ok && r.sessionID == id && r.owner == owner {
		if !r.used.CompareAndSwap(false, true) {
			return harness.RunResult{}, harness.ErrBusy
		}
	} else {
		var release func()
		var err error
		ctx, release, err = s.Admit(ctx, owner, id)
		if err != nil {
			return harness.RunResult{}, err
		}
		defer release()
		ctx.Value(reservationKey{}).(*reservation).used.Store(true)
	}
	if len(input) == 0 {
		return harness.RunResult{}, fmt.Errorf("%w: prompt must contain content", harness.ErrInvalidInput)
	}
	if err := s.Store.requireForegroundSession(ctx, id); err != nil {
		return harness.RunResult{}, err
	}
	// The foreground admission lease serializes this lookup with insertion
	// across all transports. A duplicate need not reopen the model or tools.
	if submission != nil && submission.Key != "" {
		runID, err := s.PromptRun(ctx, owner, id, submission.Key)
		if err != nil {
			return harness.RunResult{}, err
		}
		if runID != "" {
			return harness.RunResult{StopReason: "end_turn"}, submission.notify(ctx, runID, true)
		}
	}
	x, err := s.Store.Session(ctx, id)
	if err != nil {
		return harness.RunResult{}, err
	}
	actualCWD, cwdErr := session.NormalizeWorkspace(x.CWD)
	if cwdErr != nil {
		return harness.RunResult{}, cwdErr
	}
	if !session.SameWorkspace(actualCWD, x.CWD) {
		return harness.RunResult{}, fmt.Errorf("%w: workspace directory was replaced", harness.ErrInvalidInput)
	}
	if err = ctx.Err(); err != nil {
		return harness.RunResult{}, err
	}
	input = maskPromptInput(input)
	if err = s.recoverIdleExecution(ctx, id, ""); err != nil {
		return harness.RunResult{}, err
	}
	if handled, err := s.goalCommand(ctx, id, input, emit, submission); handled {
		return harness.RunResult{StopReason: "end_turn"}, err
	}
	if s.Engine == nil {
		return harness.RunResult{}, fmt.Errorf("model engine is not configured")
	}
	if err = withExecutionTransaction(ctx, s.Store, func(tx *sql.Tx) error {
		_, err := s.Store.closeFailedTaskWaitTx(ctx, tx, owner, id, "", true)
		return err
	}); err != nil {
		return harness.RunResult{}, err
	}
	if err = s.Store.requireNoWaitingExecution(ctx, id); err != nil {
		return harness.RunResult{}, err
	}
	if err = s.Store.requireReconciled(ctx, id); err != nil {
		return harness.RunResult{}, err
	}
	ctx, err = stoppedToolRecoveryContext(ctx, s.Store.db, id)
	if err != nil {
		return harness.RunResult{}, err
	}
	releaseSlot, err := s.runQueue.acquire(ctx, id)
	if err != nil {
		return harness.RunResult{}, err
	}
	defer releaseSlot()
	if policy, ok := ctx.Value(approvalCeilingKey{}).(harness.BotChannelPolicy); ok {
		policy.SessionApproval = x.ApprovalMode
		if !applyBotChannelPolicy(&x, &policy) {
			return harness.RunResult{}, harness.ErrPermissionDenied
		}
	}
	if err = s.checkAutomation(ctx, x); err != nil {
		return harness.RunResult{}, err
	}
	if err = s.validateSessionRole(x); err != nil {
		return harness.RunResult{}, err
	}
	req := harness.RunRequest{Session: x, RunID: NewID(), InputID: NewID(), Input: input}
	if s.Store.BudgetLedger != nil {
		req.RootBudgetID = req.RunID
	}
	var prepared *assets.Prepared
	if s.Assets != nil {
		prepared, err = s.Assets.Prepare(ctx, x, input)
		if err != nil {
			return harness.RunResult{}, err
		}
		req.Input = prepared.Input
		media := s.CurrentMedia()
		for _, c := range req.Input {
			if c.Type == "audio" && !media.SupportsAudio(x.Model) {
				return harness.RunResult{}, errors.Join(harness.ErrModelAudioUnavailable, prepared.Finish(false))
			}
			if c.Type == "image" && !media.SupportsVision(x.Model) {
				return harness.RunResult{}, errors.Join(harness.ErrModelVisionUnavailable, prepared.Finish(false))
			}
		}
	} else {
		for _, c := range input {
			if c.Type == "resource_reference" && c.URI != "" && c.Data == "" && c.Asset == nil {
				continue
			}
			if c.Type != "text" || c.Data != "" || c.Asset != nil || c.URI != "" {
				return harness.RunResult{}, fmt.Errorf("%w: media storage is not configured", harness.ErrInvalidInput)
			}
		}
	}
	if s.executionEngine() != nil {
		return s.runDurableNew(ctx, owner, req, prepared, emit, approve, submission)
	}
	if err = s.Store.beginRun(ctx, req, submission, prepared); err != nil {
		if prepared != nil {
			err = errors.Join(err, prepared.Finish(false))
		}
		return harness.RunResult{}, err
	}
	var budgetScopes []budget.Scope
	runCtx := context.WithValue(ctx, taskActorKey{}, harness.TaskActor{OwnerID: owner, SessionID: id})
	stopBudgetHeartbeat := func() error { return nil }
	if s.Store.BudgetLedger != nil {
		scope := foregroundBudgetScope(req)
		runCtx, stopBudgetHeartbeat = keepBudgetAlive(budget.WithScope(runCtx, scope), s.Store.BudgetLedger, scope)
		budgetScopes = []budget.Scope{scope}
	}
	// Once input is accepted, every exit must close its attempt. Engine.Run
	// returns only after I/O and resources join; asset staging is cleaned before
	// the terminal run and budget transaction commits.
	defer func() {
		if s.Assets != nil {
			runErr = errors.Join(runErr, s.Assets.AbortRun(req.RunID))
		}
		heartbeatErr := stopBudgetHeartbeat()
		if cancellationOnly(runErr) || errors.Is(ctx.Err(), context.Canceled) {
			result.StopReason = "cancelled"
			if cancellationOnly(runErr) {
				runErr = nil
			}
		}
		if result.StopReason == "" {
			result.StopReason = "end_turn"
		}
		runErr = errors.Join(runErr, applyBudgetHeartbeat(&result, heartbeatErr))
		finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if finishErr := s.Store.Finish(finishCtx, req.RunID, result.StopReason, runErr, budgetScopes...); finishErr != nil {
			runErr = errors.Join(runErr, &runPersistenceError{err: finishErr})
		}
	}()
	err = submission.notify(ctx, req.RunID, false)
	if prepared != nil {
		err = errors.Join(err, prepared.Finish(true))
	}
	if err != nil {
		return harness.RunResult{}, err
	}
	// Serializes concurrent tool callbacks and their event order; the transport
	// has a separate reader so pending permissions never block cancellation.
	var eventMu sync.Mutex
	publish := func(eventCtx context.Context, e harness.RunEvent) error {
		eventMu.Lock()
		defer eventMu.Unlock()
		e.SessionID, e.RunID = id, req.RunID
		if e.Kind == "model_retry" {
			if emit != nil {
				_ = emit(eventCtx, e)
			}
			return nil
		}
		persistCtx, cancel := context.WithTimeout(context.WithoutCancel(eventCtx), 10*time.Second)
		defer cancel()
		e, err := s.Store.Append(persistCtx, e, s.Assets)
		if err != nil {
			return err
		}
		if emit != nil {
			return emit(eventCtx, e)
		}
		return nil
	}
	permissions := func(pctx context.Context, p harness.PermissionRequest) (harness.PermissionDecision, error) {
		p.ID, p.SessionID, p.RunID = NewID(), id, req.RunID
		p.ConfigVersion = x.ConfigVersion
		if !json.Valid(p.Arguments) {
			return harness.RejectOnce, fmt.Errorf("invalid tool arguments")
		}
		if err := s.Store.Approval(pctx, p); err != nil {
			return harness.RejectOnce, err
		}
		var choice auditChoice
		decision, remember, err := s.choosePermission(choice.ctx(pctx), owner, x, p, s.reviewLiveHandler(req, approve))
		if err != nil || pctx.Err() != nil {
			decision = harness.PermissionCancelled
		}
		persistCtx, cancel := context.WithTimeout(context.WithoutCancel(pctx), 10*time.Second)
		defer cancel()
		if saveErr := s.Store.auditLive(persistCtx, x, p, decision, choice, false); saveErr != nil {
			return harness.RejectOnce, saveErr
		}
		if saveErr := s.Store.Decide(persistCtx, p.ID, decision); saveErr != nil {
			return harness.RejectOnce, saveErr
		}
		if saveErr := s.rememberPermission(pctx, remember, p, decision); saveErr != nil {
			return harness.RejectOnce, saveErr
		}
		return decision, err
	}
	result, runErr = s.Engine.Run(runCtx, req, publish, permissions)
	return result, runErr
}

// A joined cleanup/persistence failure must not disappear just because a
// cancellation occurred at the same time.
func cancellationOnly(err error) bool {
	if err == nil {
		return false
	}
	if persistence, ok := err.(interface{ PersistenceFailure() bool }); ok && persistence.PersistenceFailure() {
		return false
	}
	// A transport may return context.Cause(ctx) instead of ctx.Err().
	// Only an explicit session stop is equivalent. Keep disconnects and
	// independent errors in a join visible to the caller.
	if err == context.Canceled || err == session.ErrExplicitCancel {
		return true
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		items := multi.Unwrap()
		if len(items) == 0 {
			return false
		}
		for _, item := range items {
			if !cancellationOnly(item) {
				return false
			}
		}
		return true
	}
	return cancellationOnly(errors.Unwrap(err))
}

func (s *Service) SetMode(ctx context.Context, owner, id, mode string) error {
	if mode != "default" && mode != "plan" {
		return fmt.Errorf("%w: unknown mode %q", harness.ErrInvalidInput, mode)
	}
	ctx, release, err := s.Coordinator.Begin(ctx, id, owner)
	if err != nil {
		return err
	}
	defer release()
	if err = s.Store.requireNoWaitingExecution(ctx, id); err != nil {
		return err
	}
	x, err := s.Store.Session(ctx, id)
	if err != nil {
		return err
	}
	if x.Team != nil {
		return harness.ErrPermissionDenied
	}
	x.Mode = mode
	x.ConfigVersion++
	if err = s.Store.SaveConfig(ctx, x); err != nil {
		return err
	}
	s.clearDecisions(owner, id)
	return nil
}
func (s *Service) Disconnect(ctx context.Context, owner string) error {
	s.stopSessionUpdates(owner, "")
	s.clearDecisions(owner, "")
	cleanup := func(ctx context.Context, id string) error {
		s.clearDecisions(owner, id)
		if err := joinSessionUpdates(ctx, s.stopSessionUpdates(owner, id)); err != nil {
			return err
		}
		if s.Resources != nil {
			if s.BeforeResourceRelease != nil {
				if err := s.BeforeResourceRelease(ctx, owner, id); err != nil {
					return err
				}
			}
			return s.Resources.Release(ctx, owner, id)
		}
		return nil
	}
	err := s.Coordinator.DisconnectWithCleanup(ctx, owner, cleanup)
	if s.Resources != nil {
		if ctx.Err() != nil && err != nil {
			// Stop waiting for the caller, but preserve run cleanup before owner
			// retirement closes active/pending/retired MCP generations.
			go func() {
				_ = s.Coordinator.DisconnectWithCleanup(context.Background(), owner, cleanup)
				_ = s.releaseResourceOwner(owner)
			}()
		} else {
			err = errors.Join(err, s.releaseResourceOwner(owner))
		}
	}
	return err
}

// A cached tool decision can still require secure enrollment on a remote
// client. That callback rechecks missing fields and emits only a needed form.
func resolveToolPermission(ctx context.Context, p harness.PermissionRequest, decision harness.PermissionDecision, cached bool, approve harness.PermissionHandler) (harness.PermissionDecision, error) {
	if !cached {
		if approve == nil {
			return harness.RejectOnce, nil
		}
		return approve(ctx, p)
	}
	if (decision == harness.AllowOnce || decision == harness.AllowAlways) && p.CredentialScope != nil {
		if enroll := secrets.RemoteEnrollmentHandler(ctx); enroll != nil {
			return enroll(ctx, p)
		}
	}
	return decision, nil
}

func (s *Service) checkAutomation(ctx context.Context, x harness.Session) error {
	if x.AutomationScope == "" && (x.BotChannel == nil || x.BotChannel.Scope == "") {
		return nil
	}
	return withExecutionTransaction(ctx, s.Store, func(tx *sql.Tx) error {
		return s.Store.checkAutomationTx(ctx, tx, x)
	})
}

func (s *Store) checkAutomationTx(ctx context.Context, tx *sql.Tx, x harness.Session) error {
	if x.AutomationScope == "" && (x.BotChannel == nil || x.BotChannel.Scope == "") {
		return nil
	}
	if s.CheckAutomationTx == nil {
		return harness.ErrPermissionDenied
	}
	return s.CheckAutomationTx(ctx, tx, x)
}
