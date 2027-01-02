package googleadk

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/agents"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/guard"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/hosttools"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

// The host checkpoint contains addresses and commitments only. Each worker's
// private conversation (including a result waiting for siblings) lives in its
// own native session and never appears in an ancestor's model prompt.
type roleCheckpoint struct {
	Task                guard.Delegation
	ID, Name, Version   string
	State               checkpointData
	Complete, Cancelled bool
}

func (c checkpointData) allApprovals() []approval {
	out := slices.Clone(c.Approvals)
	for _, r := range c.Delegations {
		out = append(out, r.State.allApprovals()...)
	}
	return out
}

func (c checkpointData) nestedWaits() (waits []interaction.TaskWaitBinding) {
	for _, r := range c.Delegations {
		waits = append(waits, r.State.TaskWaits...)
		waits = append(waits, r.State.nestedWaits()...)
	}
	return waits
}

func roleBinding(root Binding, id string) Binding {
	root.NativeSessionID = agents.PrivateSessionID(root.NativeSessionID, id)
	return root
}

// Validate every branch before handing the first grant to any Runner. The
// host manifest authenticates the complete tree and its approval addresses.
func (e *Engine) validateRoles(ctx context.Context, root Binding, req harness.RunRequest, saved checkpointData, h *interaction.ExecutionHooks) error {
	if len(saved.Delegations) == 0 {
		if len(h.Targets) != len(saved.Approvals) || len(h.Cancellations) != 0 {
			return harness.ErrExecutionConflict
		}
		for id, target := range h.WaitTargets {
			if !slices.Contains(saved.TaskWaits, interaction.TaskWaitBinding{NativeInterruptID: id, Wait: target}) {
				return harness.ErrExecutionConflict
			}
		}
		return nil
	}
	if h.Broker == nil || h.InputSource != nil {
		return harness.ErrExecutionConflict
	}
	anchor := e.WorkerRole
	if e.TaskID != "" {
		if req.RunID != e.TaskID || anchor.ID == "" || anchor.RootID != req.RootBudgetID || anchor.Depth < 1 || anchor.Depth >= 3 {
			return harness.ErrExecutionConflict
		}
	} else if anchor.ID != "" || anchor.Depth != 0 {
		return harness.ErrExecutionConflict
	}
	seen, ids, calls := map[string]bool{}, map[string]bool{}, map[string]bool{}
	waits := map[string]interaction.TaskWait{}
	var walk func(checkpointData, []string) error
	walk = func(c checkpointData, path []string) error {
		parent := anchor.ID
		if len(path) > 0 {
			parent = path[len(path)-1]
		}
		if anchor.Depth+len(path) > 3 || c.Format != saved.Format || c.Head == "" || c.Contract == "" || c.RoleCalls < 0 || c.Invocation == "" || c.SessionID != req.Session.ID || c.RunID != req.RunID || c.BudgetID != req.RootBudgetID || c.InputID != req.InputID {
			return harness.ErrCheckpointInvalid
		}
		for _, b := range c.TaskWaits {
			w := b.Wait
			if !h.TaskWaitsEnabled || !c.TaskWaitsEnabled || w.RoleID != parent || w.CallID == "" || w.TaskID == "" || w.RunID != req.RunID || w.SessionID != req.Session.ID || w.RootBudgetID != req.RootBudgetID || w.AfterVersion < 1 || w.CallID != b.NativeInterruptID || calls[w.CallID] {
				return harness.ErrTaskOriginConflict
			}
			calls[w.CallID] = true
			waits[w.CallID] = w
		}
		for _, a := range c.Approvals {
			if seen[a.Address] || a.Address == "" || a.CallID == "" || calls[a.CallID] || a.Intent.ID != req.RunID+"/"+a.CallID || a.Intent.RoleID != parent {
				return harness.ErrExecutionConflict
			}
			seen[a.Address], calls[a.CallID] = true, true
			cancel, stopped := h.Cancellations[a.Address]
			target, ok := h.Targets[a.Address]
			if stopped == ok {
				return harness.ErrExecutionConflict
			}
			if stopped {
				if cancel.IntentID != a.Intent.ID || cancel.IntentVersion != a.Intent.Version || !slices.Contains(path, cancel.RoleID) {
					return harness.ErrExecutionConflict
				}
			} else if target.IntentID != a.Intent.ID || target.IntentVersion != a.Intent.Version || target.GrantID == "" {
				return harness.ErrExecutionConflict
			} else if parent != "" && target.Decision != harness.AllowOnce && target.Decision != harness.RejectOnce {
				return harness.ErrPermissionDenied
			}
		}
		for _, r := range c.Delegations {
			d := r.Task
			if ids[r.ID] || r.Name == "" || r.Version == "" || d.CallID == "" || calls[d.CallID] || d.RunID != req.RunID || d.SessionID != req.Session.ID || d.InvocationID != c.Invocation || r.ID != agents.ForegroundRoleID(req.RunID, parent, d.CallID) || r.State.Native != roleBinding(root, r.ID) || r.State.ResumeModel != "" {
				return harness.ErrCheckpointInvalid
			}
			if parent != "" && d.RoleID != parent {
				return harness.ErrTaskOriginConflict
			}
			if (r.Complete || r.Cancelled) != (len(r.State.Approvals)+len(r.State.Delegations)+len(r.State.TaskWaits) == 0) || r.Complete && r.Cancelled {
				return harness.ErrCheckpointInvalid
			}
			ids[r.ID], calls[d.CallID] = true, true
			head, err := e.history(ctx, r.State.Native)
			if err != nil || head != r.State.Head {
				return errors.Join(harness.ErrExecutionUnresumable, err)
			}
			if err = walk(r.State, append(path, r.ID)); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(saved, nil); err != nil {
		return err
	}
	if len(seen) != len(h.Targets)+len(h.Cancellations) {
		return harness.ErrExecutionConflict
	}
	for id, w := range h.WaitTargets {
		if expected, ok := waits[id]; !ok || expected != w || seen[id] {
			return harness.ErrExecutionConflict
		}
	}
	return nil
}

// ADK resumes a batch of long-running calls in a single native session.
// The host wakeup map spans the tree, so filter it after validating the
// entire checkpoint and before any tool is allowed to observe its result.
func (a Attempt) resumeCalls(ctx context.Context, req harness.RunRequest, c checkpointData, g *guard.Guard, input *genai.Content, h *interaction.ExecutionHooks) error {
	local := *h
	local.WaitTargets = make(map[string]interaction.TaskWait)
	for _, b := range c.TaskWaits {
		if wait, ok := h.WaitTargets[b.NativeInterruptID]; ok {
			local.WaitTargets[b.NativeInterruptID] = wait
		}
	}
	hasNestedActivity := len(c.Delegations) > 0 && (len(h.Targets) > 0 || len(h.Cancellations) > 0 || len(h.WaitTargets) > len(local.WaitTargets))
	parts, err := a.Tools.ResumeWaits(ctx, c.TaskWaits, &local, hasNestedActivity)
	if err != nil {
		return err
	}
	if err = a.Foreground.resume(ctx, req, c, a, g, input); err != nil {
		return err
	}
	if len(parts) > 0 && a.Foreground.waiting() {
		for _, b := range c.TaskWaits {
			if err := g.KeepTaskWait(b.Wait); err != nil {
				return err
			}
		}
	} else {
		input.Parts = append(input.Parts, parts...)
	}
	return nil
}

// A single native Runner must receive only confirmations addressed to it.
func (p *permissions) localResponse(saved []approval) (*genai.Content, error) {
	if p.hooks == nil {
		return nil, harness.ErrExecutionConflict
	}
	local := *p.hooks
	local.Targets = make(map[string]interaction.PermissionResume, len(saved))
	for _, a := range saved {
		local.Targets[a.Address] = p.hooks.Targets[a.Address]
	}
	p.hooks = &local
	return p.response(saved)
}

// RoleDelivery is created by the host for one selected edge, never from
// model-provided role settings. Resume reconstructs the existing invocation.
type RoleDelivery struct {
	prior     *roleCheckpoint
	next      roleCheckpoint
	permits   *permissions
	suspended bool
}

func (d *RoleDelivery) Resume() bool    { return d.prior != nil }
func (d *RoleDelivery) Suspended() bool { return d.suspended }
func (d *RoleDelivery) Authorize(ctx context.Context, p harness.PermissionRequest) (harness.PermissionDecision, error) {
	if !p.TrustedBuiltin || !d.permitsValid() {
		return harness.RejectOnce, nil
	}
	return d.permits.decide(ctx, p)
}
func (d *RoleDelivery) permitsValid() bool {
	return d != nil && d.permits != nil && d.permits.hooks != nil
}

type RoleDriver func(context.Context, string, string, string, *RoleDelivery) (string, error)
type Foreground struct {
	engine  *Engine
	run     RoleDriver
	mu      sync.Mutex
	pending map[string]roleCheckpoint
}

func (e *Engine) NewForeground(run RoleDriver) *Foreground {
	return &Foreground{engine: e, run: run, pending: map[string]roleCheckpoint{}}
}

func (f *Foreground) Start(ctx context.Context, call, role, prompt string) (string, error) {
	d := newDelivery(ctx, nil)
	text, err := f.run(ctx, call, role, prompt, d)
	if err != nil || !d.suspended {
		return text, err
	}
	if err = f.keep(call, d.next); err != nil {
		return "", err
	}
	return "", hosttools.ErrDelegationPending
}

func newDelivery(ctx context.Context, prior *roleCheckpoint) *RoleDelivery {
	return &RoleDelivery{prior: prior, permits: &permissions{hooks: interaction.FromContext(ctx), pending: map[string]approval{}}}
}

func (f *Foreground) keep(id string, state roleCheckpoint) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.pending[id]; ok || id == "" || state.ID == "" {
		return harness.ErrExecutionConflict
	}
	f.pending[id] = state
	return nil
}

func (f *Foreground) waiting() bool {
	if f == nil {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.pending) != 0
}

func (f *Foreground) collect(g *guard.Guard) ([]roleCheckpoint, error) {
	tasks := g.Delegations()
	if f == nil {
		if len(tasks) != 0 {
			return nil, harness.ErrExecutionConflict
		}
		return nil, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, d := range tasks {
		r, ok := f.pending[d.CallID]
		if !ok || r.Task.CallID != "" {
			return nil, harness.ErrExecutionConflict
		}
		r.Task = d
		f.pending[d.CallID] = r
	}
	var results []roleCheckpoint
	for id, r := range f.pending {
		if r.Task.CallID != id {
			return nil, harness.ErrExecutionConflict
		}
		results = append(results, r)
	}
	slices.SortFunc(results, func(a, b roleCheckpoint) int { return strings.Compare(a.Task.CallID, b.Task.CallID) })
	return results, nil
}

const cancelledRoleResult = "The delegated task was cancelled."

func stopped(r roleCheckpoint, h *interaction.ExecutionHooks) bool {
	for _, a := range r.State.allApprovals() {
		if h.Cancellations[a.Address].RoleID == r.ID {
			return true
		}
	}
	return false
}

func (f *Foreground) completedAnswer(ctx context.Context, r roleCheckpoint) (string, error) {
	if r.Cancelled {
		return cancelledRoleResult, nil
	}
	b := r.State.Native
	res, err := f.engine.Sessions.Get(ctx, &session.GetRequest{AppName: b.AppName, UserID: b.UserID, SessionID: b.NativeSessionID})
	if err != nil {
		return "", err
	}
	events := res.Session.Events()
	for i := events.Len() - 1; i >= 0; i-- {
		ev := events.At(i)
		if ev.InvocationID != r.State.Invocation || ev.Author != "worker" || ev.Partial || !ev.IsFinalResponse() || ev.Content == nil || ev.Content.Role != genai.RoleModel {
			continue
		}
		var text strings.Builder
		for _, part := range ev.Content.Parts {
			if part != nil && !part.Thought {
				text.WriteString(part.Text)
			}
		}
		if text.Len() > 0 {
			return text.String(), nil
		}
	}
	return "", harness.ErrExecutionUnresumable
}

func (f *Foreground) resume(ctx context.Context, req harness.RunRequest, c checkpointData, a Attempt, g *guard.Guard, input *genai.Content) error {
	if len(c.Delegations) == 0 {
		return nil
	}
	h := interaction.FromContext(ctx)
	if f == nil || h == nil {
		return harness.ErrExecutionUnresumable
	}
	for _, r := range c.Delegations {
		if err := g.ValidateDelegation(ctx, r.Task); err != nil {
			return err
		}
	}
	// ADK expects all outstanding task results as one delivery. If one
	// branch pauses again, hold its siblings' native final answers until
	// that delivery; no successful worker is ever dispatched a second time.
	pending := len(g.TaskWaits()) != 0
	states := slices.Clone(c.Delegations)
	answers := make([]string, len(states))
	for i, r := range states {
		var err error
		switch {
		case r.Complete || r.Cancelled:
			answers[i], err = f.completedAnswer(ctx, r)
		case stopped(r, h):
			broker, ok := h.Broker.(interaction.RoleCancellationBroker)
			if !ok {
				return harness.ErrExecutionConflict
			}
			err = broker.CancelStoppedRole(ctx, r.ID)
			r.State.Approvals = nil
			r.State.Delegations = nil
			r.State.TaskWaits = nil
			r.Cancelled = true
			answers[i] = cancelledRoleResult
			states[i] = r
		default:
			d := newDelivery(ctx, &r)
			scoped := interaction.WithPermissionProvenance(ctx, interaction.PermissionProvenance{RootID: req.RootBudgetID, RoleID: r.Task.RoleID, OperationID: r.Task.OperationID})
			answers[i], err = f.run(scoped, r.Task.CallID, r.Name, "", d)
			if err == nil {
				if d.next.ID != r.ID || !d.suspended && answers[i] == "" {
					return harness.ErrExecutionUnresumable
				}
				d.next.Task = r.Task
				states[i] = d.next
				pending = pending || d.suspended
			}
		}
		if err != nil {
			return err
		}
	}
	if pending {
		for _, r := range states {
			if err := f.keep(r.Task.CallID, r); err != nil {
				return err
			}
		}
		return nil
	}
	for i, r := range states {
		part, err := a.Tools.ResumeDelegation(ctx, r.Task, answers[i])
		if err != nil {
			return err
		}
		input.Parts = append(input.Parts, part)
	}
	return nil
}
