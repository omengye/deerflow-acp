package deerflow

import (
	"context"
	"errors"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/acp/delivery"
	bt "github.com/omengye/deerflow-acp/go-harness/internal/task"
)

func backgroundAPIError(err error) error {
	switch {
	case errors.Is(err, bt.ErrNotFound):
		return errors.Join(harness.ErrNotFound, err)
	case errors.Is(err, bt.ErrVersionConflict), errors.Is(err, bt.ErrIllegalTransition), errors.Is(err, bt.ErrAlreadyTerminal):
		return errors.Join(harness.ErrExecutionConflict, err)
	default:
		return err
	}
}

// BackgroundTaskMetadata identifies the accepted external agent even before its
// process has started. Task-tree polling uses this view to avoid loading diffs.
func (h *backgroundHost) BackgroundTaskMetadata(ctx context.Context, actor harness.TaskActor, id string) (harness.BackgroundTask, error) {
	for range 3 {
		task, err := h.service.Get(ctx, actor, id)
		if err != nil {
			return task, err
		}
		binding, err := h.service.BindingForTask(ctx, actor, id)
		if err != nil {
			return task, err
		}
		_, spec, err := h.specs.Load(ctx, binding)
		if err != nil {
			return task, err
		}
		if job := spec.External; job != nil {
			task.External = &harness.ExternalDelivery{Agent: job.Agent}
			if job.SessionWorkspace && !job.Worktree {
				task.External.Workspace = binding.Workspace
			}
		}
		task.Resources, err = h.taskResources(ctx, id, spec.Extension)
		if err != nil {
			return task, err
		}
		if task.Status != "waiting_input" {
			if task.Status == "running" {
				if pending := h.externalPermissions.current(task.RootSessionID, id); pending != nil {
					task.Status = "waiting_input"
					task.Interaction = pending.interaction(task.Version)
				}
			}
			return task, nil
		}
		pending, err := h.interactions.Interaction(ctx, actor, binding)
		if err != nil {
			return task, err
		}
		if pending == nil || pending.TaskVersion != task.Version {
			continue
		}
		task.Interaction = pending
		return task, nil
	}
	return harness.BackgroundTask{}, harness.ErrExecutionConflict
}

func (h *backgroundHost) BackgroundTask(ctx context.Context, actor harness.TaskActor, id string) (out harness.BackgroundTask, err error) {
	defer func() { err = backgroundAPIError(err) }()
	return h.externalTaskView(ctx, actor, id, true)
}

func (h *backgroundHost) externalTaskView(ctx context.Context, actor harness.TaskActor, id string, withDiff bool) (harness.BackgroundTask, error) {
	out, err := h.BackgroundTaskMetadata(ctx, actor, id)
	if err == nil && out.External != nil {
		root := out.RootSessionID
		if root == "" {
			root = out.SessionID
		}
		var report *harness.ExternalDelivery
		report, err = delivery.Read(h.dataDir, root, out.ID)
		if report != nil {
			out.External = report
		}
		if !withDiff {
			for i := range out.External.Changes {
				out.External.Changes[i].Diff = ""
			}
		}
		if err == nil {
			out.ExternalPending, err = h.externalPending(ctx, actor, out)
			if out.ExternalPending != nil && out.Interaction != nil {
				out.Interaction.Resumable = false
			}
		}
	}
	return out, err
}

func (h *backgroundHost) BackgroundTasks(ctx context.Context, actor harness.TaskActor, after string, limit int) (out []harness.BackgroundTask, err error) {
	defer func() { err = backgroundAPIError(err) }()
	if limit < 0 || limit > 100 {
		return nil, harness.ErrInvalidInput
	}
	tasks, err := h.service.List(ctx, actor, after, limit)
	if err != nil {
		return nil, err
	}
	for i := range tasks {
		tasks[i], err = h.BackgroundTaskMetadata(ctx, actor, tasks[i].ID)
		if err != nil {
			return nil, err
		}
	}
	return tasks, nil
}

func (h *backgroundHost) WaitBackgroundTask(ctx context.Context, actor harness.TaskActor, id string, after int64) (out harness.BackgroundTask, err error) {
	defer func() { err = backgroundAPIError(err) }()
	if after < 0 {
		return harness.BackgroundTask{}, harness.ErrInvalidInput
	}
	wait, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, err = h.service.Wait(wait, actor, id, after)
	if err != nil && !(errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil) {
		return harness.BackgroundTask{}, err
	}
	return h.BackgroundTaskMetadata(ctx, actor, id)
}

func (h *backgroundHost) CancelBackgroundTask(ctx context.Context, actor harness.TaskActor, id string) (out harness.BackgroundTask, err error) {
	defer func() { err = backgroundAPIError(err) }()
	return h.service.Cancel(ctx, actor, id, "cancelled by session owner")
}

func (h *backgroundHost) ResumeBackgroundTask(ctx context.Context, actor harness.TaskActor, id string, version int64) (out harness.BackgroundTask, err error) {
	defer func() { err = backgroundAPIError(err) }()
	task, err := h.externalTaskView(ctx, actor, id, false)
	if err != nil {
		return out, err
	}
	if task.Version != version {
		return out, harness.ErrExecutionConflict
	}
	if task.ExternalPending != nil {
		return out, harness.ErrBackgroundUncertain
	}
	if task.Status == "waiting_input" && task.Interaction != nil && task.Interaction.Kind == "cancelled_roles" {
		if !task.Interaction.Resumable || len(task.Interaction.WaitingInputs) != 0 {
			return out, harness.ErrExecutionConflict
		}
		if task.Resources != nil && task.Resources.Status != "ready" {
			return out, harness.ErrResourcesWaiting
		}
		return h.service.ResolveApproval(ctx, actor, id, harness.TaskApproval{ID: task.Interaction.ID, TaskVersion: version})
	}
	return h.service.ReleaseSuspensionVersion(ctx, actor, id, version)
}

func (h *backgroundHost) ApproveBackgroundTask(ctx context.Context, actor harness.TaskActor, id string, request harness.TaskApproval) (out harness.BackgroundTask, err error) {
	defer func() { err = backgroundAPIError(err) }()
	if pending := h.externalPermissions.current(actor.SessionID, id); pending != nil {
		task, err := h.service.Get(ctx, actor, id)
		if err != nil {
			return out, err
		}
		if !pending.acceptsVersion(request.TaskVersion, task) {
			return out, harness.ErrExecutionConflict
		}
		if err = h.authorizeExternalReply(ctx, pending, request); err != nil {
			return out, err
		}
		return task, nil
	}
	return h.service.ResolveApproval(ctx, actor, id, request)
}

func (h *backgroundHost) BackgroundNotifications(ctx context.Context, actor harness.TaskActor, after int64, limit int) (out []harness.BackgroundNotification, err error) {
	defer func() { err = backgroundAPIError(err) }()
	if after < 0 || limit < 0 || limit > 100 {
		return nil, harness.ErrInvalidInput
	}
	return h.service.ListInbox(ctx, actor, after, limit)
}

func (h *backgroundHost) AcknowledgeBackgroundNotification(ctx context.Context, actor harness.TaskActor, id string) (err error) {
	defer func() { err = backgroundAPIError(err) }()
	return h.service.AcknowledgeInbox(ctx, actor, id)
}

var _ harness.BackgroundController = (*backgroundHost)(nil)
var _ harness.BackgroundTaskResumer = (*backgroundHost)(nil)

func (h *backgroundHost) AuthorizeBackgroundResources(ctx context.Context, actor harness.TaskActor, id string, taskVersion, resourceVersion int64) (out harness.BackgroundTask, err error) {
	defer func() { err = backgroundAPIError(err) }()
	if err = h.authorizeResources(ctx, actor, id, taskVersion, resourceVersion); err != nil {
		return out, err
	}
	return h.BackgroundTaskMetadata(ctx, actor, id)
}

var _ harness.BackgroundResourceAuthorizer = (*backgroundHost)(nil)

func (c *Client) backgroundOperation(sessionID string) (harness.TaskActor, func(), error) {
	done, err := c.operation()
	if err != nil {
		return harness.TaskActor{}, nil, err
	}
	if c.background == nil {
		done()
		return harness.TaskActor{}, nil, harness.ErrBackgroundUnavailable
	}
	return harness.TaskActor{OwnerID: c.owner, SessionID: sessionID}, done, nil
}

func (c *Client) BackgroundTask(ctx context.Context, sessionID, taskID string) (harness.BackgroundTask, error) {
	actor, done, err := c.backgroundOperation(sessionID)
	if err != nil {
		return harness.BackgroundTask{}, err
	}
	defer done()
	return c.background.BackgroundTask(ctx, actor, taskID)
}

// AuthorizeBackgroundResources grants the inspected task access to an
// explicitly reattached, compatible MCP connection. It does not resolve tool
// approvals or uncertain effects, or release a suspended execution.
func (c *Client) AuthorizeBackgroundResources(ctx context.Context, sessionID, taskID string, taskVersion, resourceVersion int64) (harness.BackgroundTask, error) {
	actor, done, err := c.backgroundOperation(sessionID)
	if err != nil {
		return harness.BackgroundTask{}, err
	}
	defer done()
	return c.background.AuthorizeBackgroundResources(ctx, actor, taskID, taskVersion, resourceVersion)
}

// BackgroundTasks lists tasks owned by an attached parent. after is the last
// task ID returned by the previous page; limit is at most 100 (zero uses 100).
func (c *Client) BackgroundTasks(ctx context.Context, sessionID, after string, limit int) ([]harness.BackgroundTask, error) {
	actor, done, err := c.backgroundOperation(sessionID)
	if err != nil {
		return nil, err
	}
	defer done()
	return c.background.BackgroundTasks(ctx, actor, after, limit)
}

// WaitBackgroundTask waits at most ten seconds for a newer version. Timeout
// returns the current snapshot. Caller cancellation stops only this wait.
func (c *Client) WaitBackgroundTask(ctx context.Context, sessionID, taskID string, afterVersion int64) (harness.BackgroundTask, error) {
	actor, done, err := c.backgroundOperation(sessionID)
	if err != nil {
		return harness.BackgroundTask{}, err
	}
	defer done()
	return c.background.WaitBackgroundTask(ctx, actor, taskID, afterVersion)
}

func (c *Client) CancelBackgroundTask(ctx context.Context, sessionID, taskID string) (harness.BackgroundTask, error) {
	actor, done, err := c.backgroundOperation(sessionID)
	if err != nil {
		return harness.BackgroundTask{}, err
	}
	defer done()
	return c.background.CancelBackgroundTask(ctx, actor, taskID)
}

// ResumeBackgroundTask explicitly releases a safely suspended task, such as
// after a clean shutdown. version must match the current task snapshot. This
// cannot answer permission waits or replay failed/uncertain effects.
func (c *Client) ResumeBackgroundTask(ctx context.Context, sessionID, taskID string, version int64) (harness.BackgroundTask, error) {
	actor, done, err := c.backgroundOperation(sessionID)
	if err != nil {
		return harness.BackgroundTask{}, err
	}
	defer done()
	return c.background.ResumeBackgroundTask(ctx, actor, taskID, version)
}

// ApproveBackgroundTask resolves a saved interaction batch. The caller supplies
// only its public identity/version and decisions, never native resume targets.
// Every answer is validated and committed with the native resume transition.
func (c *Client) ApproveBackgroundTask(ctx context.Context, sessionID, taskID string, request harness.TaskApproval) (harness.BackgroundTask, error) {
	actor, done, err := c.backgroundOperation(sessionID)
	if err != nil {
		return harness.BackgroundTask{}, err
	}
	defer done()
	return c.background.ApproveBackgroundTask(ctx, actor, taskID, request)
}

func (c *Client) BackgroundNotifications(ctx context.Context, sessionID string, after int64, limit int) ([]harness.BackgroundNotification, error) {
	actor, done, err := c.backgroundOperation(sessionID)
	if err != nil {
		return nil, err
	}
	defer done()
	return c.background.BackgroundNotifications(ctx, actor, after, limit)
}

func (c *Client) AcknowledgeBackgroundNotification(ctx context.Context, sessionID, notificationID string) error {
	actor, done, err := c.backgroundOperation(sessionID)
	if err != nil {
		return err
	}
	defer done()
	return c.background.AcknowledgeBackgroundNotification(ctx, actor, notificationID)
}
