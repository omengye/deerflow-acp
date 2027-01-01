package googleadk

import (
	"context"
	"errors"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
)

type refreshBroker struct {
	interaction.InteractionBroker
	choice harness.PermissionDecision
}

func (b refreshBroker) ResolvePermission(context.Context, harness.PermissionRequest, interaction.PermissionIntent, string) (harness.PermissionDecision, error) {
	return b.choice, nil
}

func TestADKApprovalResponseIdentity(t *testing.T) {
	for _, mode := range []string{"refresh", "duplicate_address", "duplicate_call", "duplicate_intent", "blank_address", "blank_call", "blank_intent", "blank_grant", "invalid_version", "downgraded", "upgraded"} {
		t.Run(mode, func(t *testing.T) {
			saved := []approval{
				{CallID: "first", Address: "a", Intent: interaction.PermissionIntent{ID: "i1", Version: 1}},
				{CallID: "second", Address: "b", Intent: interaction.PermissionIntent{ID: "i2", Version: 2}},
			}
			switch mode {
			case "duplicate_address":
				saved[1].Address = "a"
			case "duplicate_call":
				saved[1].CallID = "first"
			case "duplicate_intent":
				saved[1].Intent.ID = "i1"
			case "blank_address":
				saved[1].Address = " "
			case "blank_call":
				saved[1].CallID = "\t"
			case "blank_intent":
				saved[1].Intent.ID = " "
			case "invalid_version":
				saved[1].Intent.Version = 0
			}
			targets := map[string]interaction.PermissionResume{}
			for _, a := range saved {
				targets[a.Address] = interaction.PermissionResume{Decision: harness.AllowSecretRefresh, GrantID: "grant-" + a.CallID, IntentID: a.Intent.ID, IntentVersion: a.Intent.Version}
			}
			if mode == "duplicate_address" {
				targets["unused"] = targets["a"]
			}
			if mode == "blank_grant" {
				v := targets["b"]
				v.GrantID = " "
				targets["b"] = v
			}
			broker := refreshBroker{choice: harness.AllowSecretRefresh}
			if mode == "downgraded" {
				broker.choice = harness.AllowOnce
			}
			if mode == "upgraded" {
				v := targets["a"]
				v.Decision = harness.AllowOnce
				targets["a"] = v
			}
			p := permissions{hooks: &interaction.ExecutionHooks{Broker: broker, Targets: targets}}
			msg, err := p.response(saved)
			if mode != "refresh" && mode != "downgraded" && mode != "upgraded" {
				if !errors.Is(err, harness.ErrExecutionConflict) || msg != nil || len(p.pending) != 0 {
					t.Fatalf("invalid resume accepted: err=%v pending=%d", err, len(p.pending))
				}
				return
			}
			if err != nil || len(msg.Parts) != 2 || msg.Parts[0].FunctionResponse.Response["confirmed"] != true {
				t.Fatalf("refresh response: %v %v", msg, err)
			}
			choice, err := p.decide(t.Context(), harness.PermissionRequest{ToolCallID: "first"})
			if mode == "refresh" {
				if err != nil || choice != harness.AllowSecretRefresh {
					t.Fatalf("lost refresh: %s %v", choice, err)
				}
			} else if !errors.Is(err, harness.ErrPermissionDenied) {
				t.Fatalf("changed grant accepted: %s %v", choice, err)
			}
		})
	}
}
