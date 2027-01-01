package guard

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

type rejectedProposal string

func (e rejectedProposal) SkillRejectionCode() string { return string(e) }
func (e rejectedProposal) Error() string              { return "private-proposal-id" }

func TestInvalidCandidateGuidanceDoesNotEchoArguments(t *testing.T) {
	req := harness.PermissionRequest{
		ToolName: "skill_manage", TrustedBuiltin: true,
		Arguments: json.RawMessage(`{"action":"get","target":"private-target"}`),
	}
	c, ok := rejectedArguments(req, harness.MarkToolNotExecuted(harness.ErrInvalidInput))
	if !ok || string(c.request.Arguments) != "{}" || c.receipt.Error != invalidCandidateGuidance {
		t.Fatal("preflight must replace raw arguments with fixed guidance")
	}
	for _, err := range []error{nil, harness.MarkToolNotExecuted(rejectedProposal("invalid_request"))} {
		response := skillRejection(c, err)
		body, marshalErr := json.Marshal(response)
		if marshalErr != nil || response["code"] != "invalid_request" || response["error"] != invalidCandidateGuidance ||
			response["live_skill_changed"] != false || strings.Contains(string(body), "private-") {
			t.Fatal("candidate failure must remain actionable without revealing the target")
		}
	}
}

func TestSkillRejectionRequiresCertifiedLocalOutcome(t *testing.T) {
	rejection := harness.MarkToolNotExecuted(rejectedProposal("not_found"))
	for _, tc := range []struct {
		name  string
		err   error
		state harness.ReceiptState
	}{
		{"rejected", rejection, harness.ReceiptNotExecuted},
		{"unknown", rejectedProposal("not_found"), ""},
		{"unclassified", harness.MarkToolNotExecuted(errors.New("private-target")), harness.ReceiptNotExecuted},
		{"untrusted-code", harness.MarkToolNotExecuted(rejectedProposal("private-code")), harness.ReceiptNotExecuted},
		{"partial", errors.Join(rejection, errors.New("private-transport")), ""},
		{"uncertain", errors.Join(rejection, harness.ErrCommandUncertain), ""},
		{"extension", rejection, harness.ReceiptNotExecuted},
		{"remote", rejection, harness.ReceiptNotExecuted},
		{"unclaimed", rejection, harness.ReceiptNotExecuted},
		{"write-failed", rejection, harness.ReceiptNotExecuted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig()
			var ends int
			cfg.Emit = func(_ context.Context, e harness.RunEvent) error {
				ends++
				if e.Kind != "tool_end" || e.Status != "failed" || e.Receipt == nil || e.Receipt.State != tc.state {
					t.Fatal("wrong terminal receipt")
				}
				if tc.name == "write-failed" {
					return harness.ErrReceiptConflict
				}
				return nil
			}
			g, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			ctx := &toolContext{}
			c := call{request: harness.PermissionRequest{ToolName: "skill_manage", TrustedBuiltin: tc.name != "extension"}}
			if tc.name == "remote" {
				c.source.Server = "external"
			}
			g.active.Store(ctx, &activeCall{call: c, claimed: tc.name != "unclaimed"})
			resp, err := g.afterTool(ctx, nil, nil, nil, tc.err)
			if ends != 1 || (resp != nil) != (tc.name == "rejected") || (err != nil) != (tc.name == "write-failed") {
				t.Fatalf("ends=%d response=%v err=%v", ends, resp != nil, err)
			}
			if resp != nil && (resp["ok"] != false || resp["live_skill_changed"] != false || resp["code"] != "not_found") {
				t.Fatal("wrong proposal rejection")
			}
			if wire, _ := json.Marshal(resp); strings.Contains(string(wire), "private-") {
				t.Fatal("exposed diagnostic")
			}
		})
	}
}
