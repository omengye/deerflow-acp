package deerflow

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/assets"
	"github.com/omengye/deerflow-acp/go-harness/internal/background"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	einoengine "github.com/omengye/deerflow-acp/go-harness/internal/engine/eino"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
	"github.com/omengye/deerflow-acp/go-harness/internal/mcp"
	"github.com/omengye/deerflow-acp/go-harness/internal/network"
	hr "github.com/omengye/deerflow-acp/go-harness/internal/runtime"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
	bt "github.com/omengye/deerflow-acp/go-harness/internal/task"
)

const backgroundAgentVersion = "deerflow-child-v1"
const backgroundRoleVersion = "deerflow-role-v2"
const backgroundCatalogVersion = "deerflow-role-v3"
const backgroundTreeVersion = "deerflow-tree-v4"
const backgroundMixedVersion = "deerflow-mixed-v5"

// backgroundHost rebuilds every native attempt from durable child-owned state.
// It is process-owned; no foreground tool/provider closure is registered with
// the native task manager. Public assembly enables it only with the full broker.
type backgroundHost struct {
	dataDir             string
	externalAgents      map[string]harness.ACPAgentConfig
	allowExternal       bool
	externalPermissions externalPermissionQueue
	store               *sqlite.Store
	runtime             *hr.Service
	engine              *einoengine.Engine
	router              *builtinRouter
	assets              *assets.Store
	mcp                 *mcp.Manager
	specs               *hr.BackgroundExecutionStore
	interactions        *hr.BackgroundInteractionStore
	ledger              *background.LedgerAdapter
	service             *background.Service
	policy              string
	legacyPolicy        string
	roleV2Policy        string
	policies            atomic.Pointer[backgroundPolicies]
	resourceMu          sync.Mutex
	resourceAdmission   sync.RWMutex
	resourceAttempts    map[string]*backgroundResourceAttempt
	onBotAlert          func(kind, sessionID, targetID string, version int64, summary string)
}

type backgroundPolicies struct {
	policy       string
	roleV2Policy string
	legacyPolicy string
	// superseded holds hashes replaced by live model reloads in this process,
	// keyed by supersededPolicyKey. Reloads change only model settings (other
	// changes require a restart), so a superseded hash differs from the
	// current one only in model identity and grants nothing more. Accepting it
	// lets tasks admitted before a reload run on the reloaded catalog instead
	// of failing validation and being retried forever.
	superseded map[string]struct{}
}

const (
	policySlotLegacy  = "legacy"
	policySlotRoleV2  = "role-v2"
	policySlotCatalog = "catalog"
)

func supersededPolicyKey(slot, policy string) string { return slot + ":" + policy }

// accepts reports whether hash is the current policy for slot or one that a
// live model reload replaced.
func (p backgroundPolicies) accepts(slot, current, hash string) bool {
	if hash == "" {
		return false
	}
	if hash == current {
		return true
	}
	_, ok := p.superseded[supersededPolicyKey(slot, hash)]
	return ok
}

type backgroundSpecKey struct{}

func (h *backgroundHost) currentPolicies() backgroundPolicies {
	if p := h.policies.Load(); p != nil {
		return *p
	}
	return backgroundPolicies{
		policy:       h.policy,
		roleV2Policy: h.roleV2Policy,
		legacyPolicy: h.legacyPolicy,
	}
}

func (h *backgroundHost) reloadModels(cfg Config) error {
	policy, err := backgroundHostPolicyVersion(cfg, 3)
	if err != nil {
		return err
	}
	roleV2Policy, err := backgroundHostPolicy(cfg)
	if err != nil {
		return err
	}
	legacy := cfg
	legacy.Subagents = nil
	legacyPolicy, err := backgroundHostPolicy(legacy)
	if err != nil {
		return err
	}
	snapshot := backgroundPolicies{
		policy:       policy,
		roleV2Policy: roleV2Policy,
		legacyPolicy: legacyPolicy,
		superseded:   map[string]struct{}{},
	}
	// Reloads are serialized by the client's manage lock, so the previous
	// snapshot cannot change between this load and the store below.
	previous := h.currentPolicies()
	maps.Copy(snapshot.superseded, previous.superseded)
	for slot, old := range map[string]string{
		policySlotCatalog: previous.policy,
		policySlotRoleV2:  previous.roleV2Policy,
		policySlotLegacy:  previous.legacyPolicy,
	} {
		if old != "" {
			snapshot.superseded[supersededPolicyKey(slot, old)] = struct{}{}
		}
	}
	h.policies.Store(&snapshot)
	h.runtime.SetContinuationPolicies(policy, map[int]string{
		1: legacyPolicy,
		2: roleV2Policy,
		3: policy,
		4: policy,
		5: policy,
		6: policy,
	})
	return nil
}

func backgroundHostPolicy(cfg Config) (string, error) {
	return backgroundHostPolicyVersion(cfg, 1)
}

func backgroundHostPolicyVersion(cfg Config, version int) (string, error) {
	// Provider credentials stay process-local. Their presence is neither an
	// execution grant nor part of an immutable checkpoint resource identity.
	var toolPolicy *harness.ToolPolicy
	if cfg.ToolPolicy.Allowlist != nil || len(cfg.ToolPolicy.Denylist) > 0 {
		toolPolicy = &cfg.ToolPolicy
	}
	var routes map[string]harness.ModelRoute
	if (version >= 3 || cfg.Subagents != nil) && cfg.ModelRoutes != nil {
		routes = make(map[string]harness.ModelRoute, len(cfg.ModelRoutes))
		for name, route := range cfg.ModelRoutes {
			route.APIKey = ""
			routes[name] = route
		}
	}
	if version >= 3 {
		cfg.Subagents = nil
	}
	data, err := json.Marshal(struct {
		Version                               int
		Provider, BaseURL, Model, Instruction string
		MaxIterations                         int
		DisableSubagents                      bool
		Media                                 harness.MediaConfig
		ToolPolicy                            *harness.ToolPolicy `json:",omitempty"`
		PermissionMode                        harness.PermissionMode
		PermissionRules                       harness.PermissionRuleSet     `json:",omitempty"`
		Subagents                             *harness.SubagentsConfig      `json:",omitempty"`
		ModelRoutes                           map[string]harness.ModelRoute `json:",omitempty"`
		Network                               string                        `json:",omitempty"`
	}{version, cfg.Provider, cfg.BaseURL, cfg.Model, cfg.Instruction, cfg.MaxIterations, cfg.DisableSubagents, cfg.Media, toolPolicy, cfg.PermissionMode, cfg.PermissionRules, cfg.Subagents, routes, network.Fingerprint(cfg.Network)})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

func newBackgroundHost(ctx context.Context, cfg Config, store *sqlite.Store, runtime *hr.Service, engine *einoengine.Engine, ledger *budget.Ledger, assets *assets.Store, manager *mcp.Manager, workers int) (*backgroundHost, error) {
	if store == nil || runtime == nil || engine == nil || ledger == nil {
		return nil, harness.ErrBackgroundUnavailable
	}
	h := &backgroundHost{dataDir: cfg.DataDir, store: store, runtime: runtime, engine: engine, assets: assets, mcp: manager}
	h.externalPermissions.changed = store.Status.ExternalChanged
	var err error
	h.externalAgents = cfg.ACPAgents
	h.allowExternal = cfg.ToolPolicy.Allows("invoke_acp_agent")
	if h.policy, err = backgroundHostPolicyVersion(cfg, 3); err != nil {
		return nil, err
	}
	if h.roleV2Policy, err = backgroundHostPolicy(cfg); err != nil {
		return nil, err
	}
	legacy := cfg
	legacy.Subagents = nil
	if h.legacyPolicy, err = backgroundHostPolicy(legacy); err != nil {
		return nil, err
	}
	runtime.ContinuationHostPolicy = h.policy
	runtime.ContinuationHostPolicies = map[int]string{1: h.legacyPolicy, 2: h.roleV2Policy, 3: h.policy, 4: h.policy, 5: h.policy, 6: h.policy}
	initialPolicies := backgroundPolicies{policy: h.policy, roleV2Policy: h.roleV2Policy, legacyPolicy: h.legacyPolicy}
	h.policies.Store(&initialPolicies)
	runtime.SetContinuationPolicies(h.policy, runtime.ContinuationHostPolicies)
	if h.specs, err = hr.NewBackgroundExecutionStore(ctx, runtime.Store); err != nil {
		return nil, err
	}
	if err = h.initResourceStore(ctx); err != nil {
		return nil, err
	}
	runtime.BeforeResourceRelease = h.releaseResourceSession
	runtime.CheckContinuationResources = h.checkContinuationResources
	runtime.ContinuationResourceGeneration = h.continuationResourceGeneration
	runtime.PrepareContinuationResources = h.prepareContinuationResourceLease
	if h.interactions, err = hr.NewBackgroundInteractionStore(ctx, runtime.Store, h); err != nil {
		return nil, err
	}
	h.interactions.PermissionMode = cfg.PermissionMode
	h.interactions.PermissionRules = slices.Clone(cfg.PermissionRules)
	h.interactions.Reviews = h.runtime.Reviews
	h.interactions.Assets = assets
	if h.ledger, err = background.NewLedgerAdapter(store, ledger); err != nil {
		return nil, err
	}
	h.service, err = background.New(ctx, background.Config{
		Store: store, Authorizer: h, Budgets: h, Approvals: h.interactions, Waits: h.interactions, Attempts: h,
		AgentNames: []string{backgroundAgentVersion, backgroundRoleVersion, backgroundCatalogVersion, backgroundTreeVersion, backgroundMixedVersion, hr.BackgroundContinuationAgentVersion}, MaxWorkers: workers,
		RolePlacement: func(ctx context.Context, tx *sql.Tx) (*background.RolePlacement, error) {
			role, active, err := einoengine.CurrentRoleTx(ctx, tx)
			if err != nil || !active {
				return nil, err
			}
			return &background.RolePlacement{ID: role.ID, RootBudgetID: role.RootID, Depth: role.Depth}, nil
		},
		HeartbeatInterval: min(5*time.Second, h.ledger.HeartbeatInterval()),
		OnTransitionTx:    h.transitionTx,
	})
	if err != nil {
		return nil, err
	}
	runtime.BackgroundContinuation = h.processContinuation
	return h, nil
}

type backgroundContinuationKey struct{}

func (h *backgroundHost) processContinuation(ctx context.Context, owner, root, notificationID string) (harness.BackgroundTask, error) {
	c, existing, err := h.runtime.PrepareBackgroundContinuation(ctx, owner, root, notificationID)
	if err != nil {
		return harness.BackgroundTask{}, err
	}
	actor := harness.TaskActor{OwnerID: owner, SessionID: root}
	if existing != "" {
		return h.service.Get(ctx, actor, existing)
	}
	ctx = c.Context(context.WithValue(ctx, backgroundContinuationKey{}, c))
	ctx = context.WithValue(ctx, backgroundSpecKey{}, c.Spec)
	return h.service.SubmitContinuation(ctx, actor, c.Binding, c.Input, c.Description(), c.CheckTx)
}

func (h *backgroundHost) AuthorizeTaskAccess(ctx context.Context, actor harness.TaskActor) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return h.runtime.Coordinator.Authorize(actor.SessionID, actor.OwnerID)
}

func (h *backgroundHost) Validate(ctx context.Context, binding background.Binding) error {
	var spec hr.BackgroundExecutionSpec
	if proposed, ok := ctx.Value(backgroundSpecKey{}).(hr.BackgroundExecutionSpec); ok {
		spec = proposed
	} else {
		var err error
		_, spec, err = h.specs.Load(ctx, binding)
		if err != nil {
			return err
		}
	}
	contract, err := spec.Contract()
	if err != nil {
		return err
	}
	policies := h.currentPolicies()
	wantVersion, wantPolicy, slot := backgroundAgentVersion, policies.legacyPolicy, policySlotLegacy
	if spec.Version == 2 {
		wantVersion, wantPolicy, slot = backgroundRoleVersion, policies.roleV2Policy, policySlotRoleV2
	} else if spec.Version == 3 {
		wantVersion, wantPolicy, slot = backgroundCatalogVersion, policies.policy, policySlotCatalog
	} else if spec.Version == 4 {
		wantVersion, wantPolicy, slot = backgroundTreeVersion, policies.policy, policySlotCatalog
	} else if spec.Version == 5 {
		wantVersion, wantPolicy, slot = backgroundMixedVersion, policies.policy, policySlotCatalog
	} else if spec.Version == 6 {
		wantVersion, wantPolicy, slot = hr.BackgroundContinuationAgentVersion, policies.policy, policySlotCatalog
	}
	if !policies.accepts(slot, wantPolicy, spec.HostPolicy) || binding.AgentVersion != wantVersion || spec.AgentVersion != wantVersion || binding.ExecutionContract != contract {
		return harness.ErrTaskOriginConflict
	}
	var extension extensionState
	if err = json.Unmarshal(spec.Extension, &extension); err != nil || extension.Version != 1 {
		return harness.ErrBackgroundUnavailable
	}
	if extension.MCPGeneration != "" {
		return harness.ErrResourcesIncompatible
	}
	if err = h.validateResources(ctx, binding, spec); err != nil {
		return err
	}
	tx, err := h.store.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = h.specs.CheckParentPolicyTx(ctx, tx, binding, spec); err != nil {
		return err
	}
	if _, proposing := ctx.Value(backgroundSpecKey{}).(hr.BackgroundExecutionSpec); proposing {
		if err = h.specs.CheckChildReuseTx(ctx, tx, binding, spec); err != nil {
			if errors.Is(err, harness.ErrTaskOriginConflict) {
				return harness.MarkToolNotExecuted(err)
			}
			return err
		}
	}
	return tx.Commit()
}

func (h *backgroundHost) BindTaskTx(ctx context.Context, tx *sql.Tx, binding background.Binding) error {
	spec, ok := ctx.Value(backgroundSpecKey{}).(hr.BackgroundExecutionSpec)
	if !ok {
		return harness.ErrTaskOriginConflict
	}
	if err := h.specs.BindTx(ctx, tx, binding, spec); err != nil {
		return err
	}
	if err := h.bindResourcesTx(ctx, tx, binding, spec); err != nil {
		return err
	}
	if spec.Continuation != nil {
		c, ok := ctx.Value(backgroundContinuationKey{}).(*hr.BackgroundContinuation)
		if !ok {
			return harness.ErrPermissionDenied
		}
		if err := c.CommitTx(ctx, tx, binding); err != nil {
			return err
		}
		return h.ledger.BindTaskTx(ctx, tx, binding)
	}
	if spec.Role != nil {
		engine := h.engine
		if spec.Roles != nil {
			var err error
			engine, err = engine.WithRoleCatalog(spec.Roles)
			if err != nil {
				return err
			}
		}
		placement := einoengine.RolePlacement{Depth: 1}
		if spec.Version >= 4 {
			placement.Depth = spec.Depth
			if spec.ParentTaskID != "" || spec.ParentInvocationID != "" {
				placement.ParentID = "background/" + spec.ParentTaskID
				if spec.Version == 5 {
					placement.ParentID = spec.ParentInvocationID
				}
				parent, err := h.specs.ParentRoleTx(ctx, tx, binding, spec)
				if err != nil {
					return err
				}
				resolved, err := engine.ResolveDescendant(spec.Role.Name, *parent, spec.Depth-1)
				if err != nil {
					return err
				}
				if resolved.Version != spec.Role.Version {
					return harness.ErrPermissionDenied
				}
			}
		}
		if err := engine.BindPlacedRoleTx(ctx, tx, binding.RootBudgetID, binding.TaskID, *spec.Role, placement); err != nil {
			return err
		}
	}
	return h.ledger.BindTaskTx(ctx, tx, binding)
}

func (h *backgroundHost) BeforeAttempt(ctx context.Context, scope background.TaskScope) error {
	tx, err := h.store.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = h.specs.BeforeAttemptTx(ctx, tx, scope, h.ledger.BeforeAttemptTx); err != nil {
		return err
	}
	return tx.Commit()
}

func (h *backgroundHost) CommitAttemptTx(ctx context.Context, tx *sql.Tx, scope background.TaskScope, status string) error {
	return h.specs.CommitAttemptTx(ctx, tx, scope, status, h.ledger.CommitAttemptTx)
}
func (h *backgroundHost) HeartbeatAttemptTx(ctx context.Context, tx *sql.Tx, scope background.TaskScope) error {
	return h.ledger.HeartbeatAttemptTx(ctx, tx, scope)
}
func (h *backgroundHost) CheckAttemptBudget(ctx context.Context, scope background.TaskScope) error {
	return h.ledger.CheckAttemptBudget(ctx, scope)
}

func (h *backgroundHost) transitionTx(ctx context.Context, tx *sql.Tx, scope background.TaskScope, before, after *bt.Task) error {
	if before.Status == bt.StatusPending && after.Status == bt.StatusRunning && after.CancelRequestedAt == nil {
		if err := h.checkResourceTx(ctx, tx, scope.Binding.TaskID); err != nil {
			return err
		}
	}
	if err := h.specs.TransitionTx(ctx, tx, scope, before, after); err != nil {
		return err
	}
	if err := h.interactions.TransitionTx(ctx, tx, scope, before, after); err != nil {
		return err
	}
	if after != nil && (after.Status == bt.StatusCompleted || after.Status == bt.StatusFailed || after.Status == bt.StatusCanceled || after.Status == bt.StatusSuspended) {
		if err := hr.RejectPendingBackgroundSteeringTx(ctx, tx, scope.Binding.TaskID, "task_ended"); err != nil {
			return err
		}
	}
	if h.onBotAlert != nil && before != nil && after != nil && before.Status != after.Status {
		rootSession := scope.Binding.RootSession()
		taskID := scope.Binding.TaskID
		version := after.Version
		desc := strings.TrimSpace(after.Spec.Description)
		switch after.Status {
		case bt.StatusFailed:
			cb := h.onBotAlert
			go cb("failure", rootSession, taskID, version, desc)
		case bt.StatusWaitingInput:
			var pendingPerm bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM harness_background_permission_intents WHERE task_id=? AND state='pending')`, taskID).Scan(&pendingPerm); err == nil && pendingPerm {
				cb := h.onBotAlert
				go cb("approval", rootSession, taskID, version, desc)
			}
		}
	}
	return nil
}

// CheckEffectTx is called inside budget reservation/dispatch transactions.
func (h *backgroundHost) CheckEffectTx(ctx context.Context, tx *sql.Tx, scope budget.Scope) error {
	taskScope, err := background.TaskScopeForBudgetTx(ctx, tx, scope)
	if err != nil {
		return err
	}
	return h.checkAttemptTx(ctx, tx, taskScope, false)
}

func (h *backgroundHost) checkAttemptTx(ctx context.Context, tx *sql.Tx, scope background.TaskScope, allowStopping bool) error {
	if !allowStopping {
		if err := h.service.CheckEffectTx(ctx, tx, scope); err != nil {
			return err
		}
		if err := h.checkResourceRecordForTask(ctx, tx, scope.Binding.TaskID, true); err != nil {
			return err
		}
		return h.specs.CheckAttemptPolicyTx(ctx, tx, scope)
	}
	if err := h.store.Tasks().CheckAttemptTx(ctx, tx, scope.Binding.TaskID, scope.Attempt, true); err != nil {
		return err
	}
	var taskID string
	var attempt int64
	if err := tx.QueryRowContext(ctx, "SELECT task_id,attempt FROM harness_background_child_leases WHERE child_session_id=?", scope.Binding.ChildSessionID).Scan(&taskID, &attempt); err != nil {
		return err
	}
	if taskID != scope.Binding.TaskID || attempt != scope.Attempt {
		return bt.ErrLeaseLost
	}
	return nil
}

func (h *backgroundHost) Open(ctx context.Context, scope background.TaskScope) (*background.Attempt, error) {
	req, spec, err := h.specs.Load(ctx, scope.Binding)
	if err != nil {
		return nil, err
	}
	if err = h.Validate(ctx, scope.Binding); err != nil {
		return nil, err
	}
	ctx, resourceAttempt, finishResources, err := h.openResources(ctx, scope.Binding, spec)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(budget.WithScope(ctx, background.BudgetScope(scope)))
	if spec.External != nil {
		ctx = h.externalTaskContext(ctx, scope, spec)
	} else {
		ctx = interaction.WithTaskSteering(ctx, h.runtime.TaskSteeringFeed(scope.Binding.RootSession(), scope.Binding.TaskID, func(checkCtx context.Context, tx *sql.Tx) error {
			return h.checkAttemptTx(checkCtx, tx, scope, false)
		}))
	}
	broker, err := h.interactions.OpenAttempt(ctx, scope, h.checkAttemptTx)
	if err != nil {
		cancel()
		finishResources()
		return nil, err
	}
	hooks := broker.Hooks()
	ctx = interaction.WithExecutionHooks(ctx, hooks)
	binding, err := h.runtime.Store.RunEngine(ctx, req.RunID)
	if err != nil {
		cancel()
		finishResources()
		return nil, err
	}
	if binding.Engine == EngineADK {
		return h.adkWorker(ctx, cancel, finishResources, resourceAttempt, scope, req, spec, broker)
	}
	var prepared *einoengine.PreparedAttempt
	if spec.Role != nil {
		engine := h.engine
		if spec.Roles != nil {
			engine, err = engine.WithRoleCatalog(spec.Roles)
			if err != nil {
				cancel()
				finishResources()
				return nil, err
			}
		}
		if spec.Version >= 4 {
			placement := einoengine.RolePlacement{Depth: spec.Depth}
			if spec.Version >= 5 {
				placement.ParentID = spec.ParentInvocationID
			}
			if spec.ParentTaskID != "" {
				if spec.Version == 4 {
					placement.ParentID = "background/" + spec.ParentTaskID
				}
			}
			if spec.Continuation != nil {
				var roleID string
				roleID, err = h.specs.BackgroundContinuationRole(ctx, scope.Binding, spec)
				if err == nil {
					prepared, err = engine.PrepareRestoredRoleAttempt(ctx, req, scope.Binding.AgentVersion, spec.Extension, *spec.Role, placement, roleID, broker.Publish, nil, cancel)
				}
			} else {
				prepared, err = engine.PreparePlacedRoleAttempt(ctx, req, scope.Binding.AgentVersion, spec.Extension, *spec.Role, placement, broker.Publish, nil, cancel)
			}
		} else {
			prepared, err = engine.PrepareRoleAttempt(ctx, req, scope.Binding.AgentVersion, spec.Extension, *spec.Role, broker.Publish, nil, cancel)
		}
	} else {
		prepared, err = h.engine.PrepareLegacyAttempt(ctx, req, scope.Binding.AgentVersion, spec.Extension, broker.Publish, nil, cancel)
	}
	if prepared == nil {
		cancel()
		finishResources()
		return nil, err
	}
	var executionErr error
	var packet struct {
		Handoff *harness.Delegation `json:"handoff"`
	}
	// The approved origin was validated against the durable child input by Load.
	structured := json.Unmarshal([]byte(spec.OriginArguments), &packet) == nil && packet.Handoff != nil
	attempt := &background.Attempt{StructuredReport: structured, JoinAndClose: func(cleanup context.Context) error {
		defer cancel()
		defer finishResources()
		var joinErr error
		executionErr, joinErr = prepared.JoinAndCloseDetailed(cleanup)
		if h.assets != nil {
			joinErr = errors.Join(joinErr, h.assets.AbortRun(req.RunID))
		}
		return joinErr
	}, ExecutionFailure: func() error { return executionErr }}
	if resourceAttempt != nil {
		attempt.HostControls = resourceAttempt.controls
	}
	if err != nil {
		return attempt, err
	}
	if err = h.specs.PinEngineContract(ctx, scope, prepared.Contract, func(ctx context.Context, tx *sql.Tx, scope background.TaskScope) error {
		return h.checkAttemptTx(ctx, tx, scope, false)
	}); err != nil {
		return attempt, err
	}
	var nativeCancel atomic.Bool
	attempt.ObserveControl = func(control bt.ControlRequest) {
		switch control.Kind {
		case bt.ControlDrain, bt.ControlStop, bt.ControlTimeout:
			nativeCancel.Store(true)
		}
	}
	attempt.Agent = prepared.ObserveAgentWithTaskWaits(einoengine.BindExecutionAttempt(ctx, prepared.Agent, hooks, background.BudgetScope(scope)), broker.StageInterrupts, broker.StageTaskWaits, nativeCancel.Load)
	return attempt, nil
}

var _ background.AttemptFactory = (*backgroundHost)(nil)
var _ background.BudgetLedger = (*backgroundHost)(nil)
var _ background.HeartbeatBudgetLedger = (*backgroundHost)(nil)
var _ background.BudgetMonitor = (*backgroundHost)(nil)
var _ harness.BackgroundSteeringController = (*backgroundHost)(nil)

func (h *backgroundHost) SteerBackgroundTask(ctx context.Context, actor harness.TaskActor, req harness.BackgroundSteeringRequest) (out harness.BackgroundSteeringRecord, err error) {
	defer func() { err = backgroundAPIError(err) }()
	return h.runtime.SubmitBackgroundSteering(ctx, actor.OwnerID, actor.SessionID, req)
}
