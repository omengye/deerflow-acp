package background

import (
	"context"
	"encoding/json"
	"math"
	"slices"
	"strings"
	"sync/atomic"

	bt "github.com/cloudwego/eino/adk/backgroundtask"
	ds "github.com/cloudwego/eino/adk/backgroundtask/subagent"
	"github.com/omengye/deerflow-acp/go-harness/harness"
)

type adkStageKey struct{}

// DrainingADK distinguishes a manager or resource drain from stop, timeout,
// lease loss and ordinary caller cancellation. It confers no dispatch rights.
func DrainingADK(ctx context.Context) bool {
	writer, _ := ctx.Value(adkStageKey{}).(adkWriter)
	return writer.draining != nil && writer.draining.Load() && ctx.Err() == context.Canceled
}

type adkWriter struct {
	service  *Service
	state    *attemptState
	draining *atomic.Bool
}

// StageADKCheckpoint stages a host checkpoint for the running task's joined
// lifecycle transaction. The caller cannot select another task or storage key.
// Nil data deletes a completed checkpoint. A nonempty checkpoint with no
// interrupt targets is reserved for a manager-requested drain.
func StageADKCheckpoint(ctx context.Context, data []byte, targets []string) error {
	writer, _ := ctx.Value(adkStageKey{}).(adkWriter)
	v, _ := ctx.Value(attemptContextKey{}).(*attemptContext)
	scope, ok := ScopeFromContext(ctx)
	if writer.service == nil || !ok || writer.state != v.state || scope.Binding.ExecutorKey != ds.ExecutorKey || scope.Binding.TaskID == "" {
		return harness.ErrPermissionDenied
	}
	if data == nil && len(targets) != 0 || data != nil && len(data) == 0 || !validTargets(targets) {
		return harness.ErrCheckpointInvalid
	}
	return (checkpointDispatcher{service: writer.service}).stage(ctx, scope.Binding.TaskID+"/checkpoint", checkpointWrite{
		Data: slices.Clone(data), Delete: data == nil, targets: slices.Clone(targets),
	})
}

func validTargets(ids []string) bool {
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if strings.TrimSpace(id) == "" || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
}

// The manager needs only the native subagent resume address. The opaque
// runner bytes are kept in the existing fenced checkpoint store.
type adkAddress struct {
	Targets  []string `json:"target_ids,omitempty"`
	Sequence int64    `json:"sequence"`
}

func nextADKSequence(task *bt.Task) (int64, error) {
	if len(task.Checkpoint) == 0 {
		if task.Attempt != 1 || len(task.PendingResume) != 0 {
			return 0, harness.ErrCheckpointInvalid
		}
		return 1, nil
	}
	var old adkAddress
	if json.Unmarshal(task.Checkpoint, &old) != nil || old.Sequence < 1 || old.Sequence == math.MaxInt64 || !validTargets(old.Targets) {
		return 0, harness.ErrCheckpointInvalid
	}
	if len(task.PendingResume) != 0 || len(old.Targets) != 0 {
		var answers map[string]json.RawMessage
		if json.Unmarshal(task.PendingResume, &answers) != nil || len(answers) == 0 {
			return 0, harness.ErrCheckpointInvalid
		}
		for id := range answers {
			if !slices.Contains(old.Targets, id) {
				return 0, harness.ErrCheckpointInvalid
			}
		}
	}
	return old.Sequence + 1, nil
}

func (e *managedExecutor) executeADK(ctx context.Context, task *bt.Task, runtime bt.ExecutionRuntime, v *attemptContext) (*bt.ExecutionResult, error) {
	attempt := *v.attempt
	var draining atomic.Bool
	work, cancel := context.WithCancel(context.WithValue(ctx, adkStageKey{}, adkWriter{e.service, v.state, &draining}))
	defer cancel()
	v.state.mu.Lock()
	v.state.adkWorkDone = work.Done()
	v.state.mu.Unlock()
	// Observe both manager controls and resource retirement on the existing
	// control bridge. Cancel closes that bridge even when no native Runner
	// consumes its forwarding channel. Join it before reading control.
	var control bt.ControlRequest
	attempt.ObserveControl = func(c bt.ControlRequest) {
		control = c
		// Keep the standard cancellation cause. ADK can return context.Cause
		// directly, and internal control metadata is not an execution error.
		draining.Store(c.Kind == bt.ControlDrain)
		cancel()
		if v.attempt.ObserveControl != nil {
			v.attempt.ObserveControl(c)
		}
	}
	joinControls := func() {}
	if task.CancelRequestedAt != nil {
		attempt.ObserveControl(bt.ControlRequest{Kind: bt.ControlStop, Reason: task.CancelReason})
	} else {
		// A lease can be revoked while the factory is still opening resources.
		// A queued control must take effect before starting the first model call.
		for _, ch := range []<-chan bt.ControlRequest{runtime.Controls(), attempt.HostControls} {
			select {
			case c, ok := <-ch:
				if ok {
					attempt.ObserveControl(c)
				}
			default:
			}
			if work.Err() != nil {
				break
			}
		}
		if work.Err() == nil {
			_, joinControls = observeRuntimeControls(work, runtime, &attempt)
		}
	}
	defer joinControls()
	if release, ok := ctx.Value(resourceAdmissionKey{}).(func()); ok {
		release()
	}
	var text string
	var err error
	var sequence int64
	if work.Err() == nil {
		sequence, err = nextADKSequence(task)
		if err == nil && len(task.Checkpoint) > 0 {
			var exists bool
			_, exists, err = (checkpointDispatcher{service: e.service}).Get(work, task.Spec.ID+"/checkpoint")
			if err == nil && !exists {
				err = harness.ErrCheckpointInvalid
			}
		}
		// A first run has no checkpoint read to recheck ownership. Opening
		// resources may have outlasted the task or child session lease.
		if err == nil && len(task.Checkpoint) == 0 && work.Err() == nil {
			err = e.service.CheckEffect(work)
		}
		if err == nil && work.Err() == nil {
			text, err = attempt.RunADK(work)
		}
	}
	v.state.mu.Lock()
	v.state.adkClosed = true
	write := v.state.writes[task.Spec.ID+"/checkpoint"]
	v.state.mu.Unlock()
	joinControls()
	if control.Kind != "" && backgroundExecutionDiagnostic(err) != nil {
		return nil, err
	}
	switch control.Kind {
	case bt.ControlStop:
		if control.Reason == "" {
			control.Reason = "task was canceled"
		}
		return &bt.ExecutionResult{Status: bt.StatusCanceled, Error: control.Reason}, nil
	case bt.ControlTimeout:
		if control.Reason == "" {
			control.Reason = "background task timed out"
		}
		return &bt.ExecutionResult{Status: bt.StatusFailed, Error: control.Reason}, nil
	case bt.ControlDrain:
		if len(write.Data) == 0 || sequence == 0 {
			return nil, bt.ErrDrainCheckpointUnavailable
		}
	case "":
		if err != nil {
			return nil, err
		}
		if work.Err() != nil {
			return nil, work.Err()
		}
		if len(write.Data) == 0 {
			return &bt.ExecutionResult{Status: bt.StatusCompleted, Data: []byte(text)}, nil
		}
	default:
		return nil, harness.ErrExecutionConflict
	}
	status := bt.StatusWaitingInput
	if len(write.targets) == 0 {
		if control.Kind != bt.ControlDrain {
			return nil, harness.ErrCheckpointInvalid
		}
		status = bt.StatusSuspended
	}
	data, err := json.Marshal(adkAddress{Targets: write.targets, Sequence: sequence})
	if err != nil {
		return nil, err
	}
	return &bt.ExecutionResult{Status: status, Checkpoint: data}, nil
}
