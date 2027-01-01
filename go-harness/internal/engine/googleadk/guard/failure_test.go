package guard

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"google.golang.org/adk/v2/tool"
)

func TestFailedToolEvidence(t *testing.T) {
	missing := harness.MarkToolNoEffect(&fs.PathError{Op: "open", Path: "result.txt", Err: fs.ErrNotExist})
	for _, tc := range []struct {
		name               string
		err                error
		state              harness.ReceiptState
		code               string
		recoverable, fatal bool
	}{
		{"read", fmt.Errorf("reading: %w", missing), harness.ReceiptNoEffect, "unknown", true, false},
		{"arguments", harness.MarkToolNotExecuted(harness.ErrInvalidInput), harness.ReceiptNotExecuted, "unknown", true, false},
		{"network", harness.MarkToolExecutionFailed(harness.ClassifiedToolFailure("network", "remote")), harness.ReceiptFailed, "network", true, false},
		{"denied", harness.MarkToolNotExecuted(harness.ErrPermissionDenied), harness.ReceiptNotExecuted, "permission", false, false},
		{"cancelled", errors.Join(missing, context.Canceled), "", "cancelled", false, false},
		{"ambiguous", errors.Join(missing, errors.New("unconfirmed")), "", "unknown", false, false},
		{"conflicting", errors.Join(missing, harness.MarkToolExecutionFailed(fs.ErrNotExist)), "", "unknown", false, false},
		{"unknown", errors.New("no evidence"), "", "unknown", false, false},
		{"uncertain", harness.MarkToolNoEffect(harness.ErrCommandUncertain), "", "uncertain", false, false},
		{"confirmation", tool.ErrConfirmationRejected, "", "permission", false, false},
		{"quota", errors.Join(missing, &budget.LimitError{Resource: "tokens"}), "", "quota", false, true},
		{"receipt", errors.Join(missing, harness.ErrReceiptConflict), "", "unknown", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig()
			var result *harness.ToolReceipt
			cfg.Emit = func(_ context.Context, e harness.RunEvent) error {
				if e.Kind != "tool_end" || e.Status != "failed" || len(e.Content) != 1 || e.Receipt == nil || e.Content[0].Text != e.Receipt.Error {
					return errors.New("incomplete failure")
				}
				result = e.Receipt
				return nil
			}
			g, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			ctx := &toolContext{}
			g.active.Store(ctx, &activeCall{})
			_, err = g.afterTool(ctx, nil, nil, nil, tc.err)
			if (err != nil) != tc.fatal || (g.Err() != nil) != tc.fatal || result == nil || result.State != tc.state || result.FailureCode != tc.code || result.AgentRecoverable != tc.recoverable {
				t.Fatalf("receipt=%+v err=%v guard=%v", result, err, g.Err())
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if r, _ := failedReceipt(ctx, missing, nil); r.AgentRecoverable {
		t.Fatal("cancelled run entered recovery")
	}
	if r, _ := failedReceipt(t.Context(), missing, budget.ErrConflict); r.AgentRecoverable {
		t.Fatal("unsettled call entered recovery")
	}
}
