package host

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/agents"
	"golang.org/x/sync/errgroup"
)

func (e *Engine) delegationLimits() (int, int) {
	concurrent, tasks := 2, 20
	snap := e.modelSnapshot()
	if snap.Subagents != nil {
		if snap.Subagents.MaxConcurrent != nil {
			concurrent = *snap.Subagents.MaxConcurrent
		}
		if snap.Subagents.MaxTasksPerRoot != nil {
			tasks = *snap.Subagents.MaxTasksPerRoot
		}
	}
	return concurrent, tasks
}
func (e *Engine) HasRoles() bool {
	snap := e.modelSnapshot()
	return snap.Roles != nil && !snap.DisableSubAgent
}

// ResolveRole is used before durable background creation; both execution paths
// pin exactly the same recipe and intersect it with the parent's visible skills.
func (e *Engine) ResolveRole(name, selectedModel string, skills []string) (agents.Spec, error) {
	snap := e.modelSnapshot()
	if snap.Roles == nil || snap.DisableSubAgent {
		return agents.Spec{}, harness.ErrBackgroundUnavailable
	}
	if name == "" {
		name = "general-purpose"
	}
	if selectedModel == "" {
		selectedModel = snap.Model
	}
	return snap.Roles.Resolve(name, agents.Parent{Model: selectedModel, Tools: e.config.ToolPolicy, Skills: skills, MaxTurns: e.config.MaxIterations})
}

func (e *Engine) BindRoleTx(ctx context.Context, tx *sql.Tx, root, id string, spec agents.Spec) error {
	return e.BindPlacedRoleTx(ctx, tx, root, id, spec, RolePlacement{Depth: 1})
}

type RolePlacement struct {
	ParentID string `json:"parentId,omitempty"`
	Depth    int    `json:"depth"`
}

func (e *Engine) MaxRoleDepth() int {
	snap := e.modelSnapshot()
	if snap.Subagents != nil && snap.Subagents.MaxDepth != nil {
		return *snap.Subagents.MaxDepth
	}
	return 1
}

// ResolveDescendant applies the saved parent's role policy to the selected
// child. Role names in tool arguments never supply permissions or depth.
func (e *Engine) ResolveDescendant(name string, parent agents.Spec, depth int) (agents.Spec, error) {
	if name == "" {
		name = "general-purpose"
	}
	snap := e.modelSnapshot()
	maxDepth := 1
	if snap.Subagents != nil && snap.Subagents.MaxDepth != nil {
		maxDepth = *snap.Subagents.MaxDepth
	}
	if snap.Roles == nil || snap.DisableSubAgent || depth < 1 || depth >= maxDepth || !slices.Contains(parent.DelegateTo, name) {
		return agents.Spec{}, harness.ErrPermissionDenied
	}
	return snap.Roles.Resolve(name, agents.Parent{Model: parent.Model, Tools: parent.Tools, Skills: parent.Skills, MaxTurns: parent.MaxTurns, TimeoutSeconds: parent.TimeoutSeconds})
}

func (e *Engine) BindPlacedRoleTx(ctx context.Context, tx *sql.Tx, root, id string, spec agents.Spec, placement RolePlacement) error {
	if !e.HasRoles() || e.config.Delegations == nil {
		return harness.ErrBackgroundUnavailable
	}
	if err := spec.Validate(); err != nil {
		return err
	}
	if placement.Depth < 1 || placement.Depth > e.MaxRoleDepth() || (placement.Depth == 1) != (placement.ParentID == "") {
		return harness.ErrPermissionDenied
	}
	concurrent, tasks := e.delegationLimits()
	return e.config.Delegations.RegisterTx(ctx, tx, agents.Invocation{RootID: root, ID: "background/" + id, ParentID: placement.ParentID, Depth: placement.Depth, Spec: spec}, concurrent, tasks)
}

type roleWorkKey struct{}
type roleInvocationKey struct{}
type roleWork struct {
	controller *agents.Controller
	rootID, id string
	attempt    *agents.Attempt
	invocation agents.Invocation
}

// CurrentRole returns a detached host-owned recipe for an active invocation.
// It does not confer task authority; the host also checks its connection or
// worker lease and restricts operations to this invocation's descendants.
func CurrentRole(ctx context.Context) (agents.Invocation, bool, error) {
	return CurrentRoleTx(ctx, nil)
}

// Includes the legacy general-purpose task agent, which has no named role.
func IsDelegatedToolContext(ctx context.Context) bool {
	_, delegated := ctx.Value(roleInvocationKey{}).(string)
	_, role := ctx.Value(roleWorkKey{}).(roleWork)
	return delegated || role
}

func CurrentRoleTx(ctx context.Context, tx *sql.Tx) (agents.Invocation, bool, error) {
	work, ok := ctx.Value(roleWorkKey{}).(roleWork)
	if !ok {
		return agents.Invocation{}, false, nil
	}
	var checkErr error
	if tx == nil {
		checkErr = work.attempt.Check(ctx)
	} else {
		checkErr = work.attempt.CheckTx(ctx, tx)
	}
	if checkErr != nil {
		return agents.Invocation{}, false, checkErr
	}
	raw, err := json.Marshal(work.invocation)
	if err != nil {
		return agents.Invocation{}, false, err
	}
	var result agents.Invocation
	err = json.Unmarshal(raw, &result)
	return result, true, err
}

func beginRoleActivity(ctx context.Context, kind string) func() {
	work, _ := ctx.Value(roleWorkKey{}).(roleWork)
	return work.attempt.Activity(kind)
}

// Model and effect I/O own slots; a task orchestration call never holds a slot
// while waiting for its descendants. Parallel calls by one role share a slot
// through the controller's reference count until all real I/O has joined.
func beginRoleWork(ctx context.Context) (func(), error) {
	work, ok := ctx.Value(roleWorkKey{}).(roleWork)
	if !ok {
		return func() {}, nil
	}
	endQueue := beginRoleActivity(ctx, "queue")
	defer endQueue()
	release, err := work.controller.Acquire(ctx, work.rootID, work.id)
	if errors.Is(err, agents.ErrQueueFull) {
		return nil, harness.MarkToolNotExecuted(err)
	}
	if err == nil {
		if err = work.attempt.Check(ctx); err != nil {
			release()
			return nil, err
		}
	}
	return release, err
}

// A stop poll can be waiting for SQLite while renewal is due. Each has its
// own clock, and both are joined before the lease is settled.
func monitorRoleAttempt(work context.Context, attempt *agents.Attempt, stopWork context.CancelCauseFunc) func() error {
	stop := make(chan struct{})
	group, ctx := errgroup.WithContext(work)
	watch := func(interval time.Duration, check func(context.Context) error) {
		group.Go(func() error {
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-stop:
					return nil
				case <-ctx.Done():
					return nil
				case <-ticker.C:
					if err := check(ctx); err != nil {
						if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
							return nil
						}
						stopWork(err)
						return err
					}
				}
			}
		})
	}
	watch(attempt.HeartbeatInterval(), attempt.Heartbeat)
	watch(250*time.Millisecond, attempt.ProbeStop)
	return func() error {
		// Let an in-flight renewal commit before normal settlement. Cancelling
		// its SQL transaction here could manufacture an ambiguous write error.
		close(stop)
		return group.Wait()
	}
}
