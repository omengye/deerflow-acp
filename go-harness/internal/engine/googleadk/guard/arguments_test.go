package guard

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestWireArgumentsBoundToNativeCall(t *testing.T) {
	g, err := New(testConfig())
	if err != nil {
		t.Fatal(err)
	}
	ctx := &toolContext{}
	const raw = `{ "path": "out", "content": "yes" }`
	input := map[string]any{"path": "out", "content": "yes"}
	g.captureArguments("invocation", "worker", "call", "write_file", raw)
	original, err := g.call(ctx, "call", "write_file", input)
	if err != nil || string(original.request.Arguments) != raw {
		t.Fatal("provider bytes lost", err)
	}
	other, err := g.call(ctx, "other", "write_file", input)
	if err != nil || string(other.request.Arguments) == raw {
		t.Fatal("different ID inherited provider bytes", err)
	}
	for _, invalid := range []string{
		`{"path":"other","content":"yes"}`,
		`{"path":"other","path":"out","content":"yes"}`,
		`{"path":"out","Content":"yes"}`,
	} {
		g.captureArguments("invocation", "worker", "call", "write_file", invalid)
		if _, err = g.call(ctx, "call", "write_file", input); !errors.Is(err, harness.ErrReceiptConflict) {
			t.Fatal("mismatched or ambiguous bytes accepted", err)
		}
	}
	g.captureArguments("invocation", "worker", "call", "secret_manage", raw)
	if _, ok := g.arguments.Load(argumentKey{"invocation", "worker", "call", "secret_manage"}); ok {
		t.Fatal("secret arguments cached")
	}
}

func TestSkillScopeMayOnlyLoseNewOptionalReads(t *testing.T) {
	const original = `{"pinned_version":"1","name":"report","secret_plan":{"read":{"KEY":"TOKEN"},"write":["RESULT"],"credential_scope":{"service":"service"}}}`
	live := strings.Replace(original, `"KEY":"TOKEN"`, `"KEY":"TOKEN","EXTRA":"LATER"`, 1)
	if !sameSkillScope([]byte(original), []byte(live)) {
		t.Fatal("new optional binding should be removable")
	}
	for name, change := range map[string]string{
		"unavailable": strings.Replace(live, `"KEY":"TOKEN",`, "", 1),
		"rebound":     strings.Replace(live, "TOKEN", "OTHER", 1),
		"write":       strings.Replace(live, "RESULT", "OTHER", 1),
		"scope":       strings.Replace(live, `:"service"`, `:"other"`, 1),
		"version":     strings.Replace(live, `"1"`, `"2"`, 1),
		"skill":       strings.Replace(live, "report", "other", 1),
		"duplicate":   strings.Replace(live, `"name":`, `"name":"other","name":`, 1),
		"required":    strings.Replace(live, `"write":`, `"missing":["REQ"],"write":`, 1),
		"malformed":   `{}`,
	} {
		if sameSkillScope([]byte(original), []byte(change)) {
			t.Errorf("accepted %s change", name)
		}
	}
}

func TestRejectedArgumentsExposeOnlyTypedBuiltinValidation(t *testing.T) {
	p := harness.PermissionRequest{ToolName: "execute", TrustedBuiltin: true, Arguments: json.RawMessage(`{"secret":"private"}`)}
	safe := &harness.ToolArgumentError{Code: "invalid_command_arguments", Message: "invalid fields"}
	c, ok := rejectedArguments(p, harness.MarkToolNotExecuted(safe))
	if !ok || string(c.request.Arguments) != "{}" || c.receipt.State != harness.ReceiptNotExecuted || c.receipt.Error != safe.Message {
		t.Fatal("bad validation outcome")
	}
	for _, err := range []error{safe, harness.MarkToolNotExecuted(errors.New("private")), harness.MarkToolExecutionFailed(safe)} {
		if _, ok := rejectedArguments(p, err); ok {
			t.Fatal("untrusted diagnostic accepted")
		}
	}
	p.TrustedBuiltin = false
	if _, ok := rejectedArguments(p, harness.MarkToolNotExecuted(safe)); ok {
		t.Fatal("extension supplied a validation outcome")
	}
}
