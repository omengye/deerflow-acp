package guard

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestOpenCLIDiagnosticRequiresTrustedTerminalReceipt(t *testing.T) {
	const output = `{"exit_code":7,"termination_confirmed":true,"stderr":"fixture unavailable","adk_private":"private-control"}`
	terminal := harness.MarkToolExecutionFailed(errors.New("private-transport"))
	for _, tc := range []struct {
		name       string
		failure    error
		want       harness.ReceiptState
		diagnostic bool
	}{
		{"confirmed", terminal, harness.ReceiptFailed, true},
		{"unavailable", harness.MarkToolNotExecuted(errors.New("private-location")), harness.ReceiptNotExecuted, true},
		{"unknown", errors.New("private-unknown"), "", false},
		{"unconfirmed", errors.Join(terminal, harness.ErrCommandUncertain), "", false},
		{"denied", harness.MarkToolNotExecuted(harness.ErrPermissionDenied), harness.ReceiptNotExecuted, false},
		{"remote", terminal, harness.ReceiptFailed, false},
		{"extension", terminal, harness.ReceiptFailed, false},
		{"unclaimed", terminal, harness.ReceiptFailed, false},
		{"persistence", terminal, harness.ReceiptFailed, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig()
			var ends int
			cfg.Emit = func(_ context.Context, e harness.RunEvent) error {
				ends++
				if e.Kind != "tool_end" || e.Status != "failed" || e.Receipt == nil || e.Receipt.State != tc.want {
					t.Fatal("receipt changed")
				}
				if tc.name == "persistence" {
					return harness.ErrReceiptConflict
				}
				return nil
			}
			g, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			ctx := &toolContext{}
			c := call{request: harness.PermissionRequest{ToolName: "host_opencli", TrustedBuiltin: tc.name != "extension"}, content: []harness.Content{{Type: "text", Text: output}}}
			if tc.name == "remote" {
				c.source.Server = "other"
			}
			g.active.Store(ctx, &activeCall{call: c, claimed: tc.name != "unclaimed"})
			resp, err := g.afterTool(ctx, nil, nil, nil, tc.failure)
			if ends != 1 || (resp != nil) != tc.diagnostic || (err != nil) != (tc.name == "persistence") {
				t.Fatalf("ends=%d diagnostic=%t err=%v", ends, resp != nil, err)
			}
			wire, _ := json.Marshal(resp)
			if strings.Contains(string(wire), "private-") {
				t.Fatal("untrusted diagnostic exposed")
			}
			if tc.name == "confirmed" && (resp["termination_confirmed"] != true || resp["stderr"] != "fixture unavailable") {
				t.Fatal("missing confirmed command output")
			}
			if tc.name == "unavailable" && resp["stderr"] != nil {
				t.Fatal("reported output on a command that never started")
			}
		})
	}
}
