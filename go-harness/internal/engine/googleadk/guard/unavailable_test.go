package guard

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/toolconfirmation"
)

// ADK passes a bare Tool for an absent declaration. The marker by itself
// must never convert drift, stale confirmation or a real tool into feedback.
type missingTool struct{}

func (missingTool) Name() string        { return "write" }
func (missingTool) Description() string { return "unknown" }
func (missingTool) IsLongRunning() bool { return false }

func TestUnavailableToolCannotHideChangedAuthority(t *testing.T) {
	for _, mode := range []string{"revoked", "confirmation", "undeclared-real", "binding-changed", "receipt-failed"} {
		t.Run(mode, func(t *testing.T) {
			ctx := &toolContext{}
			var item tool.Tool = missingTool{}
			var emitted int
			cfg := testConfig()
			cfg.Authorize = func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
				t.Fatal("authorization reached")
				return "", harness.ErrPermissionDenied
			}
			cfg.Emit = func(context.Context, harness.RunEvent) error { emitted++; return harness.ErrReceiptConflict }
			sourceErr := error(harness.ErrPermissionDenied)
			if mode == "revoked" {
				sourceErr = nil
			}
			if mode == "binding-changed" {
				sourceErr = harness.ErrResourcesWaiting
			}
			cfg.Source = func(agent.ReadonlyContext, string) (Source, error) { return Source{}, sourceErr }
			g, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "revoked":
				if _, err = g.beforeModel(ctx, &model.LLMRequest{Tools: map[string]any{"write": testTool(t)}}); err != nil {
					t.Fatal(err)
				}
				sourceErr = harness.ErrPermissionDenied
			case "confirmation":
				ctx.approval = &toolconfirmation.ToolConfirmation{Confirmed: true}
			case "undeclared-real":
				item = testTool(t)
			}
			expect, count := sourceErr, 0
			if mode == "receipt-failed" {
				expect, count = harness.ErrReceiptConflict, 1
			}
			if out, err := g.beforeTool(ctx, item, nil); out != nil || !errors.Is(err, expect) || !errors.Is(g.Err(), expect) || emitted != count {
				t.Fatalf("authority failure hidden: response=%v err=%v guard=%v emitted=%d", out, err, g.Err(), emitted)
			}
		})
	}
}

func TestLocalFailureRequiresDefinitiveExtensionReceipt(t *testing.T) {
	g, err := New(testConfig())
	if err != nil {
		t.Fatal(err)
	}
	terminal := func() call {
		r, err := failedReceipt(context.Background(), harness.MarkToolExecutionFailed(errors.New("fixture failed")), nil)
		if err != nil {
			t.Fatal(err)
		}
		return call{request: harness.PermissionRequest{ToolName: "extension"}, receipt: r}
	}
	if got := g.localFailure(terminal()); len(got) != 1 || got["error"] != "Tool failed: fixture failed" {
		t.Fatalf("unexpected extension feedback: %v", got)
	}
	oversized := terminal()
	oversized.receipt.Error = strings.Repeat("private detail", 200)
	if got := g.localFailure(oversized); got == nil || strings.Contains(got["error"].(string), "private detail") {
		t.Fatalf("oversized feedback escaped: %v", got)
	}
	for name, change := range map[string]func(*call){
		"unconfirmed": func(c *call) { c.receipt = nil },
		"uncertain":   func(c *call) { c.receipt.State = harness.ReceiptUncertain },
		"ineligible":  func(c *call) { c.receipt.AgentRecoverable = false },
		"builtin":     func(c *call) { c.request.TrustedBuiltin = true },
		"opencli":     func(c *call) { c.request.ToolName = "host_opencli" },
		"server":      func(c *call) { c.request.MCPServer = "server" },
		"remote":      func(c *call) { c.request.MCPTool = "remote" },
		"binding":     func(c *call) { c.source.Binding = "remote" },
	} {
		c := terminal()
		change(&c)
		if got := g.localFailure(c); got != nil {
			t.Errorf("unexpected local diagnostic for %s: %v", name, got)
		}
	}
}
