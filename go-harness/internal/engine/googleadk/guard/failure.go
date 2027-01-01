package guard

import (
	"context"
	"errors"
	"io/fs"
	"net"
	"os"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
	"google.golang.org/adk/v2/tool"
)

// A failure code describes the cause. Only native typed evidence can certify
// an outcome. Neither a tool name nor text returned by an endpoint can do so.
func failureCode(err error) string {
	var quota *budget.LimitError
	var classified *harness.ToolFailureError
	switch {
	case errors.Is(err, harness.ErrCommandUncertain):
		return "uncertain"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, harness.ErrPermissionDenied), errors.Is(err, fs.ErrPermission), errors.Is(err, tool.ErrConfirmationRejected):
		return "permission"
	case errors.As(err, &quota):
		return "quota"
	case errors.As(err, &classified):
		switch classified.Code {
		case "network", "permission", "quota", "rate_limit", "remote", "invalid_skill_edit_arguments":
			return classified.Code
		}
	}
	// PathError and LinkError also implement net.Error.
	var pathErr *fs.PathError
	var linkErr *os.LinkError
	var network net.Error
	if !errors.As(err, &pathErr) && !errors.As(err, &linkErr) && errors.As(err, &network) {
		return "network"
	}
	return "unknown"
}

// Every independent error in a join must certify the same outcome. For
// example, a no-effect read joined with a storage failure is not proof.
func certifiedOutcome(err error) harness.ReceiptState {
	switch e := err.(type) {
	case *harness.ToolNotExecutedError:
		return harness.ReceiptNotExecuted
	case *harness.ToolNoEffectError:
		return harness.ReceiptNoEffect
	case *harness.ToolExecutionFailedError:
		return harness.ReceiptFailed
	case interface{ Unwrap() []error }:
		var common harness.ReceiptState
		for _, child := range e.Unwrap() {
			state := certifiedOutcome(child)
			if state == "" || common != "" && state != common {
				return ""
			}
			common = state
		}
		return common
	case interface{ Unwrap() error }:
		return certifiedOutcome(e.Unwrap())
	default:
		return ""
	}
}

// A definitive reservation refusal after tool_start leaves no grant to settle.
// Close this call before the host finalizes the turn. Storage errors and
// temporary capacity waits still require the ordinary recovery path.
func (g *Guard) failBeforeDispatch(ctx context.Context, c call, err error) error {
	if limit, ok := err.(*budget.LimitError); ok && !limit.Temporary {
		c.receipt = &harness.ToolReceipt{State: harness.ReceiptNotExecuted, FailureCode: "quota", Error: "Tool budget exhausted before dispatch."}
		c.content = []harness.Content{{Type: "text", Text: c.receipt.Error}}
		err = errors.Join(err, g.emit(context.WithoutCancel(ctx), c, "tool_end", "failed"))
	}
	return g.fail(err)
}

func failedReceipt(ctx context.Context, err, settleErr error) (*harness.ToolReceipt, error) {
	r := &harness.ToolReceipt{Error: secrets.MaskOutput(err.Error()), FailureCode: failureCode(err)}
	var persistence interface{ PersistenceFailure() bool }
	var quota *budget.LimitError
	if errors.As(err, &persistence) || errors.As(err, &quota) ||
		errors.Is(err, budget.ErrScope) || errors.Is(err, budget.ErrConflict) ||
		errors.Is(err, budget.ErrUnknown) || errors.Is(err, budget.ErrClock) ||
		errors.Is(err, harness.ErrReceiptConflict) || errors.Is(err, harness.ErrExecutionConflict) ||
		errors.Is(err, tool.ErrConfirmationRequired) {
		return r, err
	}
	if r.FailureCode == "uncertain" || errors.Is(err, tool.ErrConfirmationRejected) {
		return r, nil
	}
	r.State = certifiedOutcome(err)
	r.AgentRecoverable = r.State != "" && ctx.Err() == nil && settleErr == nil &&
		r.FailureCode != "permission" && r.FailureCode != "cancelled" && r.FailureCode != "quota"
	return r, nil
}
