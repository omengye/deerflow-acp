package runtime

import (
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestPublicModesAndAutomationLimits(t *testing.T) {
	for _, mode := range []harness.PermissionMode{"", harness.PermissionModeAsk, harness.PermissionModeAuto, harness.PermissionModeFullAccess} {
		s := newSessionTestService(t)
		s.PermissionMode = mode
		x, err := s.NewSession(t.Context(), "owner", t.TempDir())
		if err != nil || x.ApprovalMode != mode.DefaultApproval() {
			t.Fatal(x, err)
		}
		count := 0
		for _, option := range s.ConfigOptions(x) {
			if option.ID == "approval" {
				for _, v := range option.Options {
					if !harness.ValidApproval(v.Value) {
						t.Fatal(v)
					}
					count++
				}
			}
		}
		if count != 3 {
			t.Fatal(count)
		}
		if err := s.SetAutomationApproval(t.Context(), "owner", x.ID, "schedule:test", "auto", true); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SetConfigOption(t.Context(), "owner", x.ID, "approval", "full_access"); err == nil {
			t.Fatal("source escalation")
		}
		y, err := s.Store.Session(t.Context(), x.ID)
		if err != nil || !y.IsReadOnly() || y.ApprovalMode != "auto" {
			t.Fatal(y, err)
		}
		if d, fixed := s.configuredPermission(y, harness.PermissionRequest{ToolName: "write_file", TrustedBuiltin: true}); d != harness.RejectOnce || !fixed {
			t.Fatal(d, fixed)
		}
	}
}
