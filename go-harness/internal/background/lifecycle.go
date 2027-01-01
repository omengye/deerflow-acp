package background

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	bt "github.com/omengye/deerflow-acp/go-harness/internal/task"
)

type checkpointWrite struct {
	Data    []byte
	Delete  bool
	targets []string
}
type attemptState struct {
	mu                    sync.Mutex
	scope                 TaskScope
	writes                map[string]checkpointWrite
	adkWorkDone           <-chan struct{}
	adkClosed             bool
	joined, ready, failed bool
	cleanupErr            error
	executionErr          error
}

func (a *attemptState) isJoined() bool { a.mu.Lock(); defer a.mu.Unlock(); return a.joined }

func (s *Service) onCreate(ctx context.Context, tx *sql.Tx, task *bt.Task) error {
	b, ok := ctx.Value(createContextKey{}).(Binding)
	if !ok {
		request, has := ctx.Value(nativeContextKey{}).(*nativeSubmission)
		if !has {
			return errors.New("background: task creation lacks an authorized binding")
		}
		prepared, err := prepareSubmission(request.actor, Submission{Binding: request.binding, Spec: task.Spec})
		if err != nil {
			return err
		}
		b = prepared.Binding
	}
	if b.TaskID != task.Spec.ID || b.ExecutorKey != task.Spec.ExecutorKey || b.ParentSessionID != task.Spec.SessionID {
		return harness.ErrInvalidInput
	}
	if s.config.Budgets == nil {
		return harness.ErrBackgroundUnavailable
	}
	if continuation, ok := ctx.Value(continuationSubmissionKey{}).(*continuationSubmission); ok {
		if b.ContinuationOf == "" || b.InvocationID == "" || continuation.check == nil || continuation.actor.SessionID != b.RootSession() {
			return harness.ErrPermissionDenied
		}
		if err := s.config.Authorizer.AuthorizeTaskAccess(ctx, continuation.actor); err != nil {
			return err
		}
		if err := continuation.check(ctx, tx, b); err != nil {
			return err
		}
	} else {
		if b.ContinuationOf != "" || b.InvocationID != "" {
			return harness.ErrPermissionDenied
		}
		if err := s.checkSubmissionTreeTx(ctx, tx, b); err != nil {
			return err
		}
	}
	// Child-session continuation is restricted to one immutable parent/workspace
	// contract. Matching a public child ID alone confers no authority.
	var previous []byte
	err := tx.QueryRowContext(ctx, "SELECT payload FROM harness_background_bindings WHERE child_session_id=? LIMIT 1", b.ChildSessionID).Scan(&previous)
	if err == nil {
		var old Binding
		if err = json.Unmarshal(previous, &old); err != nil {
			return err
		}
		if old.ParentSessionID != b.ParentSessionID || old.Workspace != b.Workspace || old.ExecutionContract != b.ExecutionContract || old.AgentVersion != b.AgentVersion || old.RootSession() != b.RootSession() || old.ParentTaskID != b.ParentTaskID || old.TaskDepth() != b.TaskDepth() || old.ParentInvocationID != b.ParentInvocationID {
			return harness.ErrPermissionDenied
		}
	} else {
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// Only the service-generated namespace may create a new child. An
		// arbitrary existing session ID must never become writable by guessing.
		if b.ChildSessionID != b.TaskID+"/session" {
			return harness.ErrPermissionDenied
		}
	}
	data, err := json.Marshal(b)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO harness_background_bindings(task_id,parent_session_id,child_session_id,origin_run_id,origin_tool_call_id,intent_hash,payload) VALUES(?,?,?,?,?,?,?)`, b.TaskID, b.ParentSessionID, b.ChildSessionID, b.OriginRunID, b.OriginToolCallID, b.IntentHash, data)
	if err != nil {
		return err
	}
	if err = insertTreeTx(ctx, tx, b); err != nil {
		return err
	}
	if b.ContinuationOf != "" {
		if _, err = tx.ExecContext(ctx, `INSERT INTO harness_background_continuation_links(task_id,previous_task_id) VALUES(?,?)`, b.TaskID, b.ContinuationOf); err != nil {
			return err
		}
	}
	return s.config.Budgets.BindTaskTx(ctx, tx, b)
}

func (s *Service) onTransition(ctx context.Context, tx *sql.Tx, before, after *bt.Task) error {
	if expected, ok := ctx.Value(suspensionVersionKey{}).(int64); ok {
		if before.Status != bt.StatusSuspended || after.Status != bt.StatusPending || before.Version != expected {
			return bt.ErrVersionConflict
		}
	}
	b, blocked, err := loadBinding(ctx, tx, after.Spec.ID)
	if err != nil {
		return err
	}
	if after.Status == bt.StatusPending && (before.Status == bt.StatusWaitingInput || before.Status == bt.StatusSuspended) {
		if err = checkTreeRunning(ctx, tx, b.TaskID); err != nil {
			return err
		}
	}
	if before.Status == bt.StatusPending && after.Status == bt.StatusRunning {
		// A retry with native stop intent may need a cleanup-only attempt.
		if after.CancelRequestedAt == nil {
			if err = checkTreeRunning(ctx, tx, b.TaskID); err != nil {
				return err
			}
		}
		if blocked != "" {
			return fmt.Errorf("%w: %s", harness.ErrBackgroundUncertain, blocked)
		}
		if err = s.acquireChildTx(ctx, tx, b, after.Attempt); err != nil {
			return err
		}
		return s.hostTransitionTx(ctx, tx, TaskScope{Binding: b, Attempt: after.Attempt}, before, after)
	}
	if before.Status == bt.StatusWaitingInput && after.Status == bt.StatusPending {
		if wakeup, ok := ctx.Value(wakeupContextKey{}).(Wakeup); ok {
			if s.config.Waits == nil || wakeup.TaskID != b.TaskID || wakeup.Version != before.Version {
				return harness.ErrPermissionDenied
			}
			if err = s.config.Waits.CommitWakeupTx(ctx, tx, b, wakeup); err != nil {
				return err
			}
		} else {
			resolution, ok := ctx.Value(resumeContextKey{}).(*resumeContext)
			if !ok || resolution.binding.TaskID != b.TaskID || s.config.Approvals == nil {
				return harness.ErrPermissionDenied
			}
			if err = s.config.Approvals.CommitResumeTx(ctx, tx, resolution.actor, b, resolution.grant); err != nil {
				return err
			}
		}
	}
	if before.Status == bt.StatusRunning && after.Status == bt.StatusRunning {
		if ledger, ok := s.config.Budgets.(HeartbeatBudgetLedger); ok {
			return ledger.HeartbeatAttemptTx(ctx, tx, TaskScope{Binding: b, Attempt: before.Attempt})
		}
		return nil
	}
	if before.Status != bt.StatusRunning {
		return s.hostTransitionTx(ctx, tx, TaskScope{Binding: b, Attempt: before.Attempt}, before, after)
	}
	scope := TaskScope{Binding: b, Attempt: before.Attempt}
	s.mu.Lock()
	state := s.attempts[attemptKey(scope)]
	s.mu.Unlock()
	if state == nil && (after.Status == bt.StatusCompleted || after.Status == bt.StatusWaitingInput || after.Status == bt.StatusSuspended) {
		return errors.New("background: checkpoint/complete transition has no joined attempt")
	}
	if state != nil {
		state.mu.Lock()
		defer state.mu.Unlock()
		if !state.ready && (after.Status == bt.StatusCanceled || after.Status == bt.StatusFailed) {
			return errors.Join(harness.ErrBackgroundUncertain, errors.New("background: native lease expired before local cleanup joined"))
		}
		if !state.ready && (after.Status == bt.StatusCompleted || after.Status == bt.StatusWaitingInput || after.Status == bt.StatusSuspended) {
			return errors.New("background: transition before attempt cleanup")
		}
		if state.cleanupErr != nil {
			// An expired attempt may become pending natively; quarantine its
			// binding so recovery never repeats uncertain external effects.
			if after.Status == bt.StatusPending {
				_, err = tx.ExecContext(ctx, "UPDATE harness_background_bindings SET blocked_reason=? WHERE task_id=?", state.cleanupErr.Error(), b.TaskID)
				return err
			}
			return errors.Join(harness.ErrBackgroundUncertain, state.cleanupErr)
		}
		if state.ready {
			if !state.joined {
				return errors.New("background: terminal transition before attempt cleanup")
			}
			expired, err := s.tasks.LeaseExpiredTx(ctx, tx, b.TaskID, before.Attempt)
			if err != nil {
				return err
			}
			if expired {
				if after.Status != bt.StatusPending && after.Status != bt.StatusFailed && after.Status != bt.StatusCanceled {
					return bt.ErrLeaseLost
				}
				if state.executionErr != nil {
					if err = persistExecutionFailureTx(ctx, tx, scope, state.executionErr); err != nil {
						return err
					}
				}
			} else {
				if s.config.Budgets == nil {
					return harness.ErrBackgroundUnavailable
				}
				if after.Status == bt.StatusCompleted || after.Status == bt.StatusFailed || after.Status == bt.StatusCanceled {
					if err = persistExecutionFailureTx(ctx, tx, scope, state.executionErr); err != nil {
						return err
					}
				}
				if err = s.config.Budgets.CommitAttemptTx(ctx, tx, scope, string(after.Status)); err != nil {
					return err
				}
				if !state.failed && (after.Status == bt.StatusWaitingInput || after.Status == bt.StatusSuspended || after.Status == bt.StatusCompleted) {
					if b.ExecutorKey == subagentKey && after.Status != bt.StatusCompleted {
						key := b.TaskID + "/checkpoint"
						write, staged := state.writes[key]
						if staged && (write.Delete || len(write.Data) == 0) {
							return errors.New("background: native pause has no runner checkpoint")
						}
						if !staged {
							var size int
							if err = tx.QueryRowContext(ctx, "SELECT length(payload) FROM eino_checkpoints WHERE id=?", key).Scan(&size); err != nil || size == 0 {
								return errors.New("background: native pause has no runner checkpoint")
							}
						}
					}
					for key, write := range state.writes {
						// Pausing keeps the native runner checkpoint; completion can
						// consume it. Failure/cancellation preserve prior bytes.
						if write.Delete {
							if after.Status == bt.StatusCompleted {
								err = s.store.DeleteCheckpointTx(ctx, tx, key)
							}
						} else if after.Status != bt.StatusCompleted {
							err = s.store.SetCheckpointTx(ctx, tx, key, write.Data)
						}
						if err != nil {
							return err
						}
					}
				}
			}
		}
	}
	if err = s.hostTransitionTx(ctx, tx, scope, before, after); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM harness_background_child_leases WHERE child_session_id=? AND task_id=? AND attempt=?", b.ChildSessionID, b.TaskID, before.Attempt)
	return err
}

func (s *Service) hostTransitionTx(ctx context.Context, tx *sql.Tx, scope TaskScope, before, after *bt.Task) error {
	if s.config.OnTransitionTx == nil {
		return nil
	}
	return s.config.OnTransitionTx(ctx, tx, scope, before, after)
}

type managedExecutor struct {
	service *Service
	inner   Handler
}

func (e *managedExecutor) ValidateExecution(ctx context.Context, task *bt.Task) error {
	b, blocked, err := loadBinding(ctx, e.service.store.DB(), task.Spec.ID)
	if err != nil {
		return err
	}
	if blocked != "" {
		return harness.ErrBackgroundUncertain
	}
	if e.service.config.Budgets == nil {
		return harness.ErrBackgroundUnavailable
	}
	if e.service.config.Attempts != nil {
		if err = e.service.config.Attempts.Validate(ctx, b); err != nil {
			return err
		}
	}
	if b.ExecutorKey != task.Spec.ExecutorKey || task.Spec.SessionID != b.ParentSessionID || len(task.ContextSnapshot) != 0 {
		return harness.ErrInvalidInput
	}
	// A stale or damaged payload must not run under the accepted binding.
	accepted, err := prepareSubmission(harness.TaskActor{OwnerID: b.SubmittedBy, SessionID: b.ParentSessionID}, Submission{Binding: b, Spec: task.Spec})
	if err != nil || accepted.Binding.IntentHash != b.IntentHash || accepted.Binding.TaskID != task.Spec.ID {
		return harness.ErrTaskOriginConflict
	}
	if b.ExecutorKey == subagentKey {
		return e.service.validateAgent(task.Spec, b)
	}
	if e.inner == nil {
		return harness.ErrBackgroundUnavailable
	}
	return nil
}
func (e *managedExecutor) Execute(ctx context.Context, task *bt.Task, runtime *workerIO) (result *outcome, returnErr error) {
	s := e.service
	b, _, err := loadBinding(ctx, s.store.DB(), task.Spec.ID)
	if err != nil {
		return nil, err
	}
	state := &attemptState{scope: TaskScope{Binding: b, Attempt: task.Attempt}, writes: map[string]checkpointWrite{}}
	s.mu.Lock()
	s.attempts[attemptKey(state.scope)] = state
	s.mu.Unlock()
	v := &attemptContext{state: state}
	ctx = context.WithValue(ctx, attemptContextKey{}, v)
	var stopMonitor func() error
	defer func() {
		if recovered := recover(); recovered != nil {
			returnErr = fmt.Errorf("background executor panic: %v", recovered)
			result = nil
		}
		// executeADK seals normal returns when it selects a checkpoint.
		// A panic or a failed Open must also fence callbacks before cleanup.
		if v.attempt != nil && v.attempt.RunADK != nil {
			state.mu.Lock()
			state.adkClosed = true
			state.mu.Unlock()
		}
		if stopMonitor != nil {
			if monitorErr := stopMonitor(); monitorErr != nil {
				returnErr = errors.Join(returnErr, monitorErr)
				result = nil
			}
		}
		var executionErr, cleanupErr error
		if v.attempt != nil {
			if v.attempt.JoinAndClose == nil {
				cleanupErr = errors.New("background: attempt returned resources without cleanup ownership")
			} else {
				executionErr, cleanupErr = joinAttempt(context.WithoutCancel(ctx), v.attempt)
			}
		}
		if executionErr != nil {
			returnErr = errors.Join(returnErr, executionErr)
			result = nil
		}
		if cleanupErr == nil && errors.Is(returnErr, bt.ErrDrainCheckpointUnavailable) {
			// Native Manager otherwise skips its final transaction for this
			// sentinel. Joined execution is safe to fail and settle durably.
			returnErr = &joinedDrainFailure{cause: returnErr}
			result = nil
		}
		state.mu.Lock()
		state.joined = cleanupErr == nil
		state.ready = true
		state.failed = returnErr != nil || cleanupErr != nil
		state.cleanupErr = cleanupErr
		state.executionErr = backgroundExecutionDiagnostic(returnErr)
		state.mu.Unlock()
		if cleanupErr != nil {
			_, persistErr := s.store.DB().ExecContext(context.WithoutCancel(ctx), "UPDATE harness_background_bindings SET blocked_reason=? WHERE task_id=?", cleanupErr.Error(), b.TaskID)
			s.mu.Lock()
			s.cleanupErr = errors.Join(s.cleanupErr, cleanupErr, persistErr)
			s.mu.Unlock()
			returnErr = errors.Join(returnErr, harness.ErrBackgroundUncertain, cleanupErr, persistErr)
			result = nil
		}
	}()
	if err = s.config.Budgets.BeforeAttempt(ctx, state.scope); err != nil {
		return nil, err
	}
	if monitor, ok := s.config.Budgets.(BudgetMonitor); ok {
		ctx, stopMonitor = startBudgetMonitor(ctx, monitor, state.scope, s.config.HeartbeatInterval)
	}
	if s.config.Attempts != nil {
		v.attempt, err = s.config.Attempts.Open(ctx, state.scope)
		if err != nil {
			return nil, err
		}
		if v.attempt == nil || v.attempt.JoinAndClose == nil {
			return nil, errors.New("background: attempt factory must provide cleanup ownership")
		}
		if v.attempt.RunADK != nil {
			if b.ExecutorKey != subagentKey || task.Spec.ExecutorKey != subagentKey || v.attempt.Agent != nil {
				return nil, harness.ErrInvalidInput
			}
		} else if b.ExecutorKey == subagentKey && (v.attempt.Agent == nil || v.attempt.Agent.Name(ctx) != b.AgentVersion) {
			return nil, errors.New("background: rebuilt agent name does not match durable registration")
		}
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	if v.attempt != nil && v.attempt.RunADK != nil {
		result, returnErr = e.executeADK(ctx, task, runtime, v)
	} else {
		runtime, stopControls := observeRuntimeControls(ctx, runtime, v.attempt)
		defer stopControls()
		if release, ok := ctx.Value(resourceAdmissionKey{}).(func()); ok {
			release()
		}
		if task.Spec.ExecutorKey == subagentKey {
			result, returnErr = s.executeLegacy(ctx, task, runtime, v.attempt)
		} else {
			result, returnErr = e.inner.Execute(ctx, task, runtime)
		}
	}
	if returnErr == nil && v.attempt != nil && v.attempt.StructuredReport && result != nil && result.Status == bt.StatusCompleted && result.Error == "" {
		result.Data = []byte(harness.FormatDelegationReport(string(result.Data)))
	}
	return result, returnErr
}

func joinAttempt(ctx context.Context, attempt *Attempt) (executionErr, cleanupErr error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("background cleanup panic: %v", recovered))
		}
	}()
	cleanupErr = attempt.JoinAndClose(ctx)
	if attempt.ExecutionFailure != nil {
		executionErr = attempt.ExecutionFailure()
	}
	return executionErr, cleanupErr
}

type resumeContextKey struct{}
type resumeContext struct {
	actor   harness.TaskActor
	binding Binding
	grant   ResumeGrant
}

func (s *Service) ResolveApproval(ctx context.Context, actor harness.TaskActor, id string, request harness.TaskApproval) (harness.BackgroundTask, error) {
	// A child can delegate and manage its descendants, but cannot provide the
	// human decision authorizing their effects.
	if _, worker := ScopeFromContext(ctx); worker {
		return harness.BackgroundTask{}, harness.ErrPermissionDenied
	}
	b, _, err := s.authorizedBinding(ctx, actor, id)
	if err != nil {
		return harness.BackgroundTask{}, err
	}
	if s.config.Approvals == nil {
		return harness.BackgroundTask{}, harness.ErrBackgroundUnavailable
	}
	grant, err := s.config.Approvals.PrepareResume(ctx, actor, b, request)
	if err != nil {
		return harness.BackgroundTask{}, err
	}
	if !json.Valid(grant.Data) || request.TaskVersion < 1 {
		return harness.BackgroundTask{}, harness.ErrInvalidInput
	}
	ctx = context.WithValue(ctx, resumeContextKey{}, &resumeContext{actor: actor, binding: b, grant: grant})
	if _, err = s.tasks.Resume(ctx, &bt.Resume{TaskID: id, ExpectedVersion: request.TaskVersion, Data: grant.Data}); err != nil {
		return harness.BackgroundTask{}, err
	}
	s.wake()
	return s.Get(ctx, actor, id)
}

// ReleaseSuspension is explicit; startup never silently resumes paused work.
func (s *Service) ReleaseSuspension(ctx context.Context, actor harness.TaskActor, id string) (harness.BackgroundTask, error) {
	b, blocked, err := s.authorizedBinding(ctx, actor, id)
	if err != nil {
		return harness.BackgroundTask{}, err
	}
	if blocked != "" {
		return harness.BackgroundTask{}, harness.ErrBackgroundUncertain
	}
	if s.config.Attempts != nil {
		if err = s.config.Attempts.Validate(ctx, b); err != nil {
			return harness.BackgroundTask{}, err
		}
	}
	current, err := s.tasks.Get(ctx, id)
	if err != nil {
		return harness.BackgroundTask{}, err
	}
	if _, err = s.tasks.ReleaseSuspension(ctx, &bt.Release{TaskID: id, ExpectedVersion: current.Version}); err != nil {
		return harness.BackgroundTask{}, err
	}
	s.wake()
	return s.Get(ctx, actor, id)
}

type suspensionVersionKey struct{}

// ReleaseSuspensionVersion requires the version the owner inspected. The check
// runs in the native transition transaction, so a concurrent cancel or another
// suspend cycle cannot accidentally authorize different saved work.
func (s *Service) ReleaseSuspensionVersion(ctx context.Context, actor harness.TaskActor, id string, expected int64) (harness.BackgroundTask, error) {
	if expected < 1 {
		return harness.BackgroundTask{}, harness.ErrInvalidInput
	}
	return s.ReleaseSuspension(context.WithValue(ctx, suspensionVersionKey{}, expected), actor, id)
}
