package deerflow

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	acpclient "github.com/omengye/deerflow-acp/go-harness/internal/acp/client"
	"github.com/omengye/deerflow-acp/go-harness/internal/acp/delivery"
	"github.com/omengye/deerflow-acp/go-harness/internal/background"
	einoengine "github.com/omengye/deerflow-acp/go-harness/internal/engine/eino"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/guard"
	hr "github.com/omengye/deerflow-acp/go-harness/internal/runtime"
	bt "github.com/omengye/deerflow-acp/go-harness/internal/task"
)

func (h *backgroundHost) externalSubmission(ctx context.Context, actor harness.TaskActor, in externalBackgroundInput, cwd string) (*hr.ExternalACPTask, error) {
	agent, ok := h.externalAgents[in.ExternalAgent]
	if !ok {
		return nil, harness.MarkToolNotExecuted(fmt.Errorf("%w: unknown external agent %q", harness.ErrInvalidInput, in.ExternalAgent))
	}
	if in.Worktree && agent.WorkspaceMode != "session" {
		return nil, harness.MarkToolNotExecuted(fmt.Errorf("%w: Git worktrees require an agent configured for the session workspace", harness.ErrInvalidInput))
	}
	ext := &hr.ExternalACPTask{Agent: in.ExternalAgent, Worktree: in.Worktree, SessionWorkspace: agent.WorkspaceMode == "session"}
	if in.FollowupTaskID == "" {
		return ext, nil
	}
	task, err := h.service.Get(ctx, actor, in.FollowupTaskID)
	if err != nil {
		return nil, err
	}
	if task.Status != "completed" || task.BlockedReason != "" {
		return nil, harness.MarkToolNotExecuted(fmt.Errorf("%w: only a completed external task can accept a followup", harness.ErrExecutionConflict))
	}
	b, err := h.service.BindingForTask(ctx, actor, task.ID)
	if err != nil {
		return nil, err
	}
	if b.ParentSessionID != actor.SessionID || b.Workspace != cwd {
		return nil, harness.ErrPermissionDenied
	}
	_, prior, err := h.specs.Load(ctx, b)
	if err != nil {
		return nil, err
	}
	if prior.External == nil || prior.External.Agent != in.ExternalAgent || (in.Worktree && !prior.External.Worktree) {
		return nil, harness.MarkToolNotExecuted(harness.ErrInvalidInput)
	}
	ext.TaskID, ext.Worktree = prior.External.TaskID, prior.External.Worktree
	if ext.TaskID == "" {
		ext.TaskID = task.ID
	}
	return ext, nil
}

type acpJobKey struct{}

func (h *backgroundHost) externalTaskContext(ctx context.Context, scope background.TaskScope, spec hr.BackgroundExecutionSpec) context.Context {
	b := scope.Binding
	job := spec.External
	key := job.TaskID
	if key == "" {
		key = b.TaskID
	}
	ctx = acpclient.WithTaskBinding(ctx, acpclient.TaskBinding{ParentSessionID: b.RootSession(), TaskID: key, Worktree: job.Worktree, RequireExisting: job.TaskID != ""})
	recorder := delivery.New(h.dataDir, b.RootSession(), b.TaskID, job.Agent)
	recorder.Changed = func() { h.store.Status.ActivityChanged(b.RootSession()) }
	callbacks := &guard.ACPJob{Agent: job.Agent, Prompt: spec.Input[0].Text, WorkspaceReady: recorder.Begin, Update: recorder.Update, Finish: recorder.Finish, Permission: func(ctx context.Context, p harness.PermissionRequest) (harness.PermissionDecision, error) {
		active, err := h.store.Tasks().Get(ctx, b.TaskID)
		if err != nil {
			return "", err
		}
		if active.Status != bt.StatusRunning || active.Attempt != scope.Attempt {
			return "", bt.ErrLeaseLost
		}
		req := harness.RunRequest{Session: spec.Parent, RunID: b.TaskID, RootBudgetID: b.RootBudgetID, Input: spec.Input}
		p.RunID, p.ID = req.RunID, hr.NewID()
		if decision, ok, err := h.runtime.BackgroundPermission(ctx, req, p); err != nil || ok {
			if err != nil {
				return "", err
			}
			current, err := h.store.Tasks().Get(ctx, b.TaskID)
			if err != nil {
				return "", err
			}
			if current.Status != bt.StatusRunning || current.Attempt != scope.Attempt || current.Version != active.Version {
				return "", bt.ErrLeaseLost
			}
			return decision, nil
		}
		decision, err := h.externalPermissions.ask(ctx, scope, active.Version, p, func(id string) error {
			return h.store.Tasks().EnqueueTaskNotification(ctx, b.TaskID, scope.Attempt, &bt.Notice{EventID: id, Kind: "external_permission", Data: []byte(`{"kind":"permission"}`)})
		})
		if err == nil {
			err = h.runtime.BackgroundExternalAnswer(ctx, req, p, decision)
		}
		return decision, err
	}}
	ctx = context.WithValue(ctx, acpJobKey{}, callbacks)
	return einoengine.WithExternalRole(ctx, (*einoengine.ExternalRole)(callbacks))
}

// A reverse permission is valid only while its exact external process is
// waiting. Saving or replaying an approval across process restarts would grant
// a different command. Reattached clients can inspect the live wait by task ID.
type externalPermissionQueue struct {
	mu      sync.Mutex
	byTask  map[string][]*externalPermission
	changed func(string)
}

type externalPermission struct {
	id       string
	version  int64 // native task version when this specific process requested permission
	scope    background.TaskScope
	request  harness.PermissionRequest
	reply    chan harness.PermissionDecision
	answered bool // protected by externalPermissionQueue.mu
}

func (q *externalPermissionQueue) ask(ctx context.Context, scope background.TaskScope, version int64, r harness.PermissionRequest, notify func(string) error) (harness.PermissionDecision, error) {
	p := &externalPermission{id: "acp/" + rand.Text(), version: version, scope: scope, request: r, reply: make(chan harness.PermissionDecision, 1)}
	id := scope.Binding.TaskID
	q.mu.Lock()
	if q.byTask == nil {
		q.byTask = map[string][]*externalPermission{}
	}
	q.byTask[id] = append(q.byTask[id], p)
	q.mu.Unlock()
	if q.changed != nil {
		q.changed(scope.Binding.RootSession())
	}
	defer func() {
		q.mu.Lock()
		entries := slices.DeleteFunc(q.byTask[id], func(other *externalPermission) bool { return other == p })
		if len(entries) == 0 {
			delete(q.byTask, id)
		} else {
			q.byTask[id] = entries
		}
		q.mu.Unlock()
		if q.changed != nil {
			q.changed(scope.Binding.RootSession())
		}
	}()
	if err := notify(p.id); err != nil {
		return "", err
	}
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case decision := <-p.reply:
		if err := ctx.Err(); err != nil {
			return "", err
		}
		return decision, nil
	}
}

func (q *externalPermissionQueue) current(root, id string) *externalPermission {
	q.mu.Lock()
	defer q.mu.Unlock()
	entries := q.byTask[id]
	if len(entries) == 0 || entries[0].answered || entries[0].scope.Binding.RootSession() != root {
		return nil
	}
	return entries[0]
}

func (q *externalPermissionQueue) pendingTasks() map[string]string {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.byTask) == 0 {
		return nil
	}
	out := make(map[string]string, len(q.byTask))
	for taskID, entries := range q.byTask {
		if len(entries) > 0 && !entries[0].answered {
			out[taskID] = entries[0].id
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (h *backgroundHost) PendingExternalPermissions() map[string]string {
	if h == nil {
		return nil
	}
	return h.externalPermissions.pendingTasks()
}

func (p *externalPermission) interaction(version int64) *harness.BackgroundInteraction {
	r := p.request
	return &harness.BackgroundInteraction{ID: p.id, TaskVersion: version, Kind: "permission", Resumable: true, WaitingInputs: []harness.ExecutionInteraction{{ID: p.id, Kind: "tool_permission", Version: 1, ToolCallID: r.ToolCallID, ToolName: r.ToolName, ArgumentsDigest: fmt.Sprintf("%x", sha256.Sum256(r.Arguments)), ConfigVersion: r.ConfigVersion}}}
}

// Heartbeats advance the native task version while the exact process, attempt,
// request ID and arguments presented to the user remain the same.
func (p *externalPermission) acceptsVersion(requested int64, task harness.BackgroundTask) bool {
	return task.Status == "running" && task.Attempt == p.scope.Attempt && requested >= p.version && requested <= task.Version
}

func (h *backgroundHost) projectExternalPermission(node *harness.TaskTreeNode) {
	if node.Mode != "background" || node.Status != "running" {
		return
	}
	if h.externalPermissions.current(node.RootSessionID, node.TaskID) == nil {
		return
	}
	node.Status = "waiting_input"
	node.Waiting = &harness.TaskTreeWaiting{Kind: "permission", IntentCount: 1, Resumable: true}
	if !slices.Contains(node.AllowedActions, "approve") {
		node.AllowedActions = append(node.AllowedActions, "approve")
	}
}

func (h *backgroundHost) authorizeExternalReply(ctx context.Context, p *externalPermission, request harness.TaskApproval) error {
	decision, err := hr.LiveBackgroundPermissionDecision(request, p.id)
	if err != nil {
		return err
	}
	tx, err := h.store.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := h.checkAttemptTx(ctx, tx, p.scope, false); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	h.externalPermissions.mu.Lock()
	defer h.externalPermissions.mu.Unlock()
	entries := h.externalPermissions.byTask[p.scope.Binding.TaskID]
	if len(entries) == 0 || entries[0] != p || p.answered {
		return harness.ErrExecutionConflict
	}
	p.answered = true
	p.reply <- decision
	return nil
}

// Return only unresolved effects of this exact physical attempt. Continuing
// from a different task in the same logical conversation cannot change history.
func (h *backgroundHost) externalPending(ctx context.Context, actor harness.TaskActor, task harness.BackgroundTask) (*harness.ExternalPromptState, error) {
	if task.External == nil {
		return nil, nil
	}
	if task.BlockedReason == "" {
		switch task.Status {
		case "pending", "running", "completed":
			return nil, nil
		case "waiting_input":
			if task.Interaction == nil || task.Interaction.Kind != "cancelled_roles" {
				return nil, nil
			}
		}
	}
	return h.unconfirmedExternalRun(ctx, actor, task.ID)
}

func (h *backgroundHost) unconfirmedExternalRun(ctx context.Context, actor harness.TaskActor, taskID string) (*harness.ExternalPromptState, error) {
	b, err := h.service.BindingForTask(ctx, actor, taskID)
	if err != nil {
		return nil, err
	}
	_, spec, err := h.specs.Load(ctx, b)
	if err != nil || spec.External == nil {
		return nil, err
	}
	key := spec.External.TaskID
	if key == "" {
		key = b.TaskID
	}
	p, err := acpclient.PendingTaskPrompt(h.dataDir, acpclient.TaskBinding{ParentSessionID: b.RootSession(), TaskID: key}, spec.External.Agent)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if p.RunID != taskID {
		return nil, nil
	}
	return &p, nil
}
