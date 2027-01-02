package host

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/agents"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/provider"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
)

// ForegroundRoles freezes the same host catalog as Admit. Only a configured
// role may be selected by the model. A tool cannot supply its own policy.
func (a Admission) ForegroundRoles(req harness.RunRequest, skills []string, maxTurns int) (map[string]agents.Spec, error) {
	snap := a.catalog
	x := req.Session
	if x.TeamControlled() || snap.DisableSubAgent || snap.Roles == nil || !a.Policy.Allows("task") || (x.ConfigVersion > 0 && !x.Subagents) {
		return nil, nil
	}
	model := x.Model
	if model == "" {
		model = snap.Model
	}
	parent := agents.Parent{Model: model, Tools: a.Policy, Skills: skills, MaxTurns: maxTurns}
	names := snap.Roles.Names()
	if x.Role != "" {
		spec, err := snap.Roles.ResolveFor(x.Role, agents.Parent{}, "session")
		if err != nil {
			return nil, err
		}
		names = slices.DeleteFunc(names, func(n string) bool { return !slices.Contains(spec.DelegateTo, n) })
	}
	out := make(map[string]agents.Spec, len(names))
	for _, name := range names {
		spec, err := snap.Roles.Resolve(name, parent)
		if err != nil {
			return nil, err
		}
		out[name] = spec
	}
	return out, nil
}

// ForegroundRoleContract pins descendants that are not themselves offered
// to a session role. The snapshot is the one used by Admit, even on reload.
func (a Admission) ForegroundRoleContract() ([]byte, error) {
	c := a.catalog.Subagents
	if c == nil || c.MaxDepth == nil || *c.MaxDepth <= 1 {
		return nil, nil
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(raw)
	return digest[:], nil
}

// ExplicitRoleTool checks the catalog before parent policy intersection.
// An omitted allowlist can inherit reads, but cannot grant mutations.
func (a Admission) ExplicitRoleTool(role, name string) bool {
	if a.catalog.Roles == nil {
		return false
	}
	return a.catalog.Roles.ExplicitTool(role, name)
}

// ForegroundChildren resolves only direct edges of a selected recipe.
// Resolve intersects tools, skills, timeouts and turn counts at each edge.
func (a Admission) ForegroundChildren(parent agents.Invocation) (map[string]agents.Spec, error) {
	snap := a.catalog
	p := parent.Spec
	if parent.Depth < 1 || p.Validate() != nil {
		return nil, harness.ErrPermissionDenied
	}
	if snap.Roles == nil || snap.DisableSubAgent || snap.Subagents == nil || snap.Subagents.MaxDepth == nil || parent.Depth >= *snap.Subagents.MaxDepth ||
		!a.Policy.Allows("task") || !p.Tools.Allows("task") || len(p.DelegateTo) == 0 {
		return nil, nil
	}
	policy := agents.Parent{Model: p.Model, Tools: p.Tools, Skills: p.Skills, MaxTurns: p.MaxTurns, TimeoutSeconds: p.TimeoutSeconds}
	children := make(map[string]agents.Spec, len(p.DelegateTo))
	for _, n := range p.DelegateTo {
		spec, err := snap.Roles.Resolve(n, policy)
		if err != nil {
			return nil, err
		}
		children[n] = spec
	}
	return children, nil
}

func (a Admission) ChildModel(spec agents.Spec) (Admission, error) {
	m := spec.Model
	r, err := textRoute(a.catalog, m)
	if err != nil {
		return Admission{}, err
	}
	if _, ok := a.catalog.ModelRoutes[m]; !ok {
		r.ProviderOwnsKey = a.catalog.ProviderOwnsKey
	}
	limit := a.catalog.ModelOutputLimits[m].Effective()
	if cap := spec.ModelSettings.MaxTokens; cap != nil && (limit == 0 || *cap < limit) {
		limit = *cap
	}
	return Admission{Route: r, Instruction: a.Instruction + "\n\n" + spec.Instruction, Media: a.Media, Thinking: a.catalog.ModelThinking[m], Efforts: a.catalog.ModelReasoningEfforts[m], OutputLimit: limit, Policy: spec.Tools, catalog: a.catalog}, nil
}

type ForegroundRoleOptions struct {
	CallID    string
	Resume    bool
	Suspended func() bool
}

// WithForegroundRole reuses the task tree, concurrency slot and cancellation
// lease shared with the background workers. The supplied callback owns the
// isolated ADK invocation, including all its model and tool I/O.
func (e *Engine) WithForegroundRole(ctx context.Context, a Admission, invocation agents.Invocation, run func(context.Context, *provider.Metrics) (string, error), options ...ForegroundRoleOptions) (answer string, err error) {
	parent, nested, err := CurrentRole(ctx)
	if err != nil {
		return "", err
	}
	if invocation.Spec.Validate() != nil || (invocation.Depth == 1) != (invocation.ParentID == "") || nested != (invocation.Depth > 1) {
		return "", harness.ErrPermissionDenied
	}
	if nested {
		if parent.RootID != invocation.RootID || parent.ID != invocation.ParentID || parent.Depth+1 != invocation.Depth {
			return "", harness.ErrPermissionDenied
		}
		children, err := a.ForegroundChildren(parent)
		if err != nil {
			return "", err
		}
		if spec, ok := children[invocation.Spec.Name]; !ok || spec.Version != invocation.Spec.Version {
			return "", harness.ErrPermissionDenied
		}
		done := beginRoleActivity(ctx, "descendant_wait")
		defer done()
	}
	var task *agents.ForegroundTask
	var suspended func() bool
	if len(options) != 0 {
		scope, valid := budget.ScopeFromContext(ctx)
		p, ok := interaction.PermissionProvenanceFromContext(ctx)
		if len(options) != 1 || options[0].Suspended == nil || !valid || !ok || scope.RootBudgetID != invocation.RootID || p.RootID != invocation.RootID || p.RoleID != invocation.ParentID {
			return "", harness.ErrPermissionDenied
		}
		work, _ := ctx.Value(roleWorkKey{}).(roleWork)
		task = &agents.ForegroundTask{RunID: scope.MemberID, CallID: options[0].CallID, OperationID: p.OperationID, Parent: work.attempt, Resume: options[0].Resume}
		suspended = options[0].Suspended
		ctx = interaction.WithPermissionProvenance(ctx, interaction.PermissionProvenance{RootID: invocation.RootID, RoleID: invocation.ID})
	}
	return e.withADKRole(ctx, a, invocation, task, suspended, run)
}

// BeginForegroundRoleIO borrows the same host slots as background workers.
// The ADK plugin releases each one before dispatching a descendant task.
func BeginForegroundRoleIO(ctx context.Context, kind string) (func(), error) {
	if _, ok := ctx.Value(roleWorkKey{}).(roleWork); !ok {
		return nil, harness.ErrPermissionDenied
	}
	release, err := beginRoleWork(ctx)
	if err != nil {
		return nil, err
	}
	done := beginRoleActivity(ctx, kind)
	return func() { done(); release() }, nil
}

// WithWorkerRole uses the existing role lease and the immutable submission
// catalog. Only the worker owns its deadline and its durable waits.
func (e *Engine) WithWorkerRole(ctx context.Context, a Admission, invocation agents.Invocation, catalog *agents.Catalog, suspended func() bool, run func(context.Context, *provider.Metrics) (string, error)) (string, error) {
	if suspended == nil || catalog == nil || catalog.Validate() != nil || invocation.Spec.Validate() != nil {
		return "", harness.ErrPermissionDenied
	}
	ctx = context.WithValue(ctx, roleCatalogKey{}, pinnedRoleCatalog{catalog})
	return e.withADKRole(ctx, a, invocation, nil, suspended, run)
}

func (e *Engine) withADKRole(ctx context.Context, a Admission, invocation agents.Invocation, task *agents.ForegroundTask, suspended func() bool, run func(context.Context, *provider.Metrics) (string, error)) (answer string, err error) {
	controller := e.config.Delegations
	if controller == nil {
		return "", harness.ErrPermissionDenied
	}
	concurrency, tasks := 2, 20
	if cfg := a.catalog.Subagents; cfg != nil {
		if cfg.MaxConcurrent != nil {
			concurrency = *cfg.MaxConcurrent
		}
		if cfg.MaxTasksPerRoot != nil {
			tasks = *cfg.MaxTasksPerRoot
		}
	}
	if task == nil {
		if err = controller.Register(ctx, invocation, concurrency, tasks); err != nil {
			return "", err
		}
	}
	// ADK acquires slots around model/tool I/O. The durable invocation
	// lease stays active while the slot is released to a nested role.
	hooks := interaction.FromContext(ctx)
	privateRole := hooks != nil && hooks.InputSource != nil && hooks.InputSource.RoleContext != nil && hooks.InputSource.RoleContext.Invocation.ID == invocation.ID
	limit := time.Duration(invocation.Spec.TimeoutSeconds * float64(time.Second))
	if task == nil && suspended != nil && !privateRole {
		limit = 0
	}
	var attempt *agents.Attempt
	if task != nil {
		attempt, err = controller.BeginForegroundAttempt(ctx, invocation, *task, concurrency, tasks, limit)
	} else {
		attempt, err = controller.BeginAttempt(ctx, invocation.ID, limit)
	}
	if err != nil {
		return "", err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), persistenceCleanupTimeout)
		defer cancel()
		if task != nil && err == nil {
			err = attempt.Check(cleanup)
		}
		err = errors.Join(err, attempt.Finish(cleanup), attempt.CheckStop(cleanup))
		state, value := "completed", &answer
		if err != nil {
			state, value = "failed", nil
			if errors.Is(err, context.Canceled) || errors.Is(err, agents.ErrStopped) {
				state = "cancelled"
			}
		} else if suspended != nil && suspended() {
			state, value = "waiting_input", nil
		}
		err = errors.Join(err, attempt.RecordState(cleanup, state, value))
	}()
	if err = attempt.RecordState(ctx, "running", nil); err != nil {
		return "", err
	}
	work := context.WithValue(ctx, roleWorkKey{}, roleWork{controller: controller, rootID: invocation.RootID, id: invocation.ID, attempt: attempt, invocation: invocation})
	if task != nil || privateRole {
		work = agents.WithForegroundAttempt(work, attempt)
	}
	if limit > 0 {
		var cancel context.CancelFunc
		work, cancel = context.WithTimeout(work, attempt.Remaining())
		defer cancel()
	}
	work, stop := context.WithCancelCause(work)
	defer stop(nil)
	join := monitorRoleAttempt(work, attempt, stop)
	defer func() { err = errors.Join(err, join(), context.Cause(work)) }()
	m := invocation.Spec.Model
	metrics := &provider.Metrics{Window: a.catalog.ContextWindows[m], Model: m, Breaker: e.breaker, CircuitKey: providerCircuitKey(a.catalog, m)}
	return run(work, metrics)
}
