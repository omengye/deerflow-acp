package hosttools

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/hosttool"
)

func TestUnavailableToolNeverDispatches(t *testing.T) {
	for _, name := range []string{"missing", "read_file", "load_skill_resource"} {
		t.Run(name, func(t *testing.T) {
			req := harness.RunRequest{RunID: "run", Session: harness.Session{ID: "session", CWD: t.TempDir()}}
			s, err := New(t.Context(), Config{Request: req, Policy: harness.ToolPolicy{Denylist: []string{"read_file"}}, Tools: []hosttool.Tool{imposter{}}, PermissionMode: harness.PermissionModeAsk,
				Permission: func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
					t.Error("unavailable call requested authorization")
					return harness.RejectOnce, nil
				}})
			if err != nil {
				t.Fatal(err)
			}
			events, result := runWithGuard(t, s, name, map[string]any{"untrusted": "private-input"}, func(_ context.Context, e harness.RunEvent) error {
				if e.ToolName != name || e.ToolCallID != "call" {
					t.Errorf("unexpected tool event: %+v", e)
				}
				switch e.Kind {
				case "tool_start":
					if string(e.Arguments) != "{}" {
						t.Error("unvalidated input leaked")
					}
				case "tool_end":
					if e.Receipt == nil || e.Receipt.State != harness.ReceiptNotExecuted || !e.Receipt.AgentRecoverable || strings.Contains(e.Receipt.Error, "private-input") {
						t.Errorf("unexpected receipt: %+v", e.Receipt)
					}
				}
				return nil
			})
			msg, _ := result["error"].(string)
			if !slices.Equal(events, []string{"tool_start:pending", "tool_end:failed"}) || len(result) != 1 || !strings.Contains(msg, "not available") || strings.Contains(msg, "private-input") {
				t.Fatalf("missing denial: events=%v response=%v", events, result)
			}
		})
	}
}
