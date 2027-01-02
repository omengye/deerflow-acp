package googleadk

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/guard"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
	"google.golang.org/adk/v2/model"
)

func onlyModelCancellation(err error) bool {
	if err == nil || err == context.Canceled {
		return true
	}
	if failure, ok := err.(interface{ PersistenceFailure() bool }); ok && failure.PersistenceFailure() {
		return false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, cause := range joined.Unwrap() {
			if !onlyModelCancellation(cause) {
				return false
			}
		}
		return errors.Is(err, context.Canceled)
	}
	cause := errors.Unwrap(err)
	return cause != nil && onlyModelCancellation(cause)
}

// A drain is eligible only while waiting for a model HTTP response. This
// record is attempt-local. No prompt, credential or model transport is saved.
type modelDrain struct {
	mu                        sync.Mutex
	draining                  func() bool
	wanted, invocation, input string
	interrupted               bool
}

// Called by the guard's BeforeModel callback before projecting transient
// progress warnings or acknowledging steering, so a drain check hashes
// deterministic persisted history and never leaks steering acks on mismatch.
func (d *modelDrain) before(req *model.LLMRequest) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.invocation, d.input, d.interrupted = "", "", false
	input, err := contract(req.Contents)
	if err != nil {
		return err
	}
	if d.wanted != "" && d.wanted != input {
		return harness.ErrExecutionUnresumable
	}
	d.wanted = ""
	d.input = input
	return nil
}

func (d *modelDrain) canceled(invocation string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.invocation = invocation
	d.interrupted = d.draining() && invocation != ""
}

func (e *Engine) validModelResume(saved checkpointData, hooks *interaction.ExecutionHooks) bool {
	return e.TaskID != "" && e.TaskID == saved.RunID && e.Draining != nil &&
		len(saved.ResumeModel) == 64 && len(saved.Approvals)+len(saved.TaskWaits) == 0 &&
		len(hooks.Targets)+len(hooks.WaitTargets)+len(hooks.Cancellations) == 0
}

// Run only after the iterator and the guard's model settlement have joined.
// An unresolved tool, partial answer or outstanding approval is never a
// license to replay the preceding model request.
func (e *Engine) stageModelDrain(ctx context.Context, d *modelDrain, saved checkpointData, g *guard.Guard, hooks *interaction.ExecutionHooks) (bool, error) {
	d.mu.Lock()
	ok := d.interrupted && d.draining() && ctx.Err() == context.Canceled && d.input != ""
	saved.Invocation, saved.ResumeModel = d.invocation, d.input
	d.mu.Unlock()
	if !ok || hooks == nil || len(saved.Approvals) != 0 || len(g.TaskWaits()) != 0 {
		return false, nil
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	receipts, err := e.Receipts.ListToolReceipts(cleanup, saved.SessionID)
	if err != nil {
		return false, err
	}
	for _, r := range receipts {
		if r.RunID == saved.RunID && r.State != harness.ReceiptCompleted && r.State != harness.ReceiptNoEffect && r.State != harness.ReceiptFailed {
			return false, nil
		}
	}
	saved.Progress = g.Progress()
	return true, e.suspend(cleanup, saved, hooks)
}
