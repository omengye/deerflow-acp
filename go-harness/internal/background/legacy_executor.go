package background

// The transition build continues to run pre-migration Eino sessions. This
// adapter has no authority to claim, cancel, or settle jobs.
import (
	"context"
	"encoding/json"
	"errors"

	"github.com/cloudwego/eino/adk"
	legacy "github.com/cloudwego/eino/adk/backgroundtask"
	ds "github.com/cloudwego/eino/adk/backgroundtask/subagent"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	bt "github.com/omengye/deerflow-acp/go-harness/internal/task"
)

func legacyCancellation(err error) bool {
	_, ok := err.(*adk.CancelError)
	return ok || err == adk.ErrStreamCanceled
}

func validateLegacyPayload(spec bt.Spec) error {
	var p agentPayload
	var messages []*schema.Message
	if json.Unmarshal(spec.Payload, &p) != nil || (&schema.HumanReadableSerializer{}).Unmarshal(p.Input.Messages, &messages) != nil || len(messages) == 0 {
		return harness.ErrInvalidInput
	}
	for _, m := range messages {
		if m == nil {
			return harness.ErrInvalidInput
		}
	}
	return nil
}

func legacyTask(task *bt.Task) (*legacy.Task, error) {
	b, err := json.Marshal(task)
	if err != nil {
		return nil, err
	}
	var t legacy.Task
	if err = json.Unmarshal(b, &t); err != nil {
		return nil, err
	}
	var p agentPayload
	if t.Spec.ExecutorKey == subagentKey && json.Unmarshal(t.Spec.Payload, &p) == nil && p.Version == 5 {
		var messages []*schema.Message
		if err = json.Unmarshal(p.Input.Messages, &messages); err != nil {
			return nil, err
		}
		raw, err := (&schema.HumanReadableSerializer{}).Marshal(messages)
		if err != nil {
			return nil, err
		}
		t.Spec.Payload, err = json.Marshal(map[string]any{"version": 4, "subagent_name": p.Name, "child_session_id": p.Child, "input": map[string]any{"messages": json.RawMessage(raw), "enable_streaming": p.Input.EnableStreaming}})
		if err != nil {
			return nil, err
		}
	}
	return &t, nil
}

// For legacy Runner submissions only. Otherwise the atomic outbox is the
// authoritative delivery route and no one writes to a parent log here.
func (s *Service) sendCreated(ctx context.Context, task *bt.Task) error {
	if sessionID, ok := adk.RunnerSessionID(ctx); ok && sessionID == task.Spec.SessionID {
		t, err := legacyTask(task)
		if err != nil {
			return err
		}
		return legacy.TaskCreatedSessionEventSender[*schema.Message]()(ctx, t)
	}
	return nil
}

type legacyRuntime struct {
	service  *Service
	task     *bt.Task
	io       *workerIO
	controls chan legacy.ControlRequest
}

func (r *legacyRuntime) Controls() <-chan legacy.ControlRequest { return r.controls }
func (r *legacyRuntime) EmitProgress(ctx context.Context, id string, data []byte) (legacy.ProgressEmission, error) {
	receipt, err := r.io.emit(ctx, id, data)
	if err != nil {
		return legacy.ProgressEmission{}, err
	}
	return legacy.ProgressEmission{EventID: receipt.Event.EventID, FirstEmission: receipt.Inserted}, nil
}
func (r *legacyRuntime) ReportTranscriptFailure(ctx context.Context, cause error) error {
	t, err := r.service.currentAttempt(ctx, r.task)
	if err != nil {
		return err
	}
	_, err = r.service.tasks.ReportTranscriptFailure(ctx, &bt.Failure{TaskID: t.Spec.ID, ExpectedVersion: t.Version, Error: boundedFailure(cause.Error())})
	return err
}

func (s *Service) executeLegacy(ctx context.Context, task *bt.Task, io *workerIO, attempt *Attempt) (*outcome, error) {
	if attempt == nil || attempt.Agent == nil {
		return nil, harness.ErrBackgroundUnavailable
	}
	t, err := legacyTask(task)
	if err != nil {
		return nil, err
	}
	exec, err := ds.NewExecutor(&ds.ExecutorConfig[*schema.Message]{
		SessionStoreFactory: func(ctx context.Context, _ *legacy.Task) (adk.SessionEventStore[*schema.Message], error) {
			return s.childStore(ctx, task)
		},
		CheckPointStore: checkpointDispatcher{service: s}, DrainCancelTimeout: s.config.DrainCancelTimeout,
	})
	if err != nil {
		return nil, err
	}
	if err = exec.Register(attempt.Agent.Name(ctx), &ds.AgentRegistration[*schema.Message]{Agent: attempt.Agent}); err != nil {
		return nil, err
	}
	if err = exec.ValidateExecution(ctx, t); err != nil {
		return nil, err
	}
	r := &legacyRuntime{service: s, task: task, io: io, controls: make(chan legacy.ControlRequest)}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		defer close(r.controls)
		for {
			select {
			case <-stop:
				return
			case c, ok := <-io.controls:
				if !ok {
					return
				}
				select {
				case <-stop:
					return
				case r.controls <- legacy.ControlRequest{Kind: legacy.ControlKind(c.Kind), Reason: c.Reason}:
				}
			}
		}
	}()
	defer func() { close(stop); <-done }()
	result, err := exec.Execute(ctx, t, r)
	if errors.Is(err, legacy.ErrDrainCheckpointUnavailable) {
		return nil, errors.Join(bt.ErrDrainCheckpointUnavailable, err)
	}
	if err != nil {
		return nil, err
	}
	if result == nil || result.Directive != "" {
		return nil, bt.ErrInvalidExecutionResult
	}
	return &outcome{Status: bt.Status(result.Status), Data: result.Data, Checkpoint: result.Checkpoint, Error: result.Error}, nil
}
