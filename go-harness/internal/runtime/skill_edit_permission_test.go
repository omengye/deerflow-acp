package runtime

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestTeamSessionEnforcesOneUseWithHostApprovalsOff(t *testing.T) {
	s := &Service{PermissionMode: harness.PermissionModeOff, decisions: map[string]harness.PermissionDecision{}}
	x := harness.Session{ID: "review", ApprovalMode: harness.ApprovalTeam}
	for _, tool := range []string{"bash", "search_memory", "task_create", "skill_edit", "history_read"} {
		if d, fixed := s.configuredPermission(x, harness.PermissionRequest{ToolName: tool, TrustedBuiltin: true}); !fixed || d != harness.RejectOnce {
			t.Fatalf("unexpected permission for %s: %v %v", tool, d, fixed)
		}
	}
	req := harness.PermissionRequest{ToolName: "write_file", TrustedBuiltin: true}
	if d, fixed := s.configuredPermission(x, req); fixed {
		t.Fatalf("unchecked edit %s", d)
	}
	calls := 0
	for i := 0; i < 2; i++ {
		d, err := s.executionPermission(context.Background(), "user", x, req, func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
			calls++
			return harness.AllowAlways, nil
		})
		if err != nil || d != harness.RejectOnce {
			t.Fatalf("persistent decision %s %v", d, err)
		}
	}
	if calls != 2 || len(s.decisions) != 0 {
		t.Fatal("team approval was reused")
	}
	req.TrustedBuiltin = false
	if d, fixed := s.configuredPermission(x, req); !fixed || d != harness.RejectOnce {
		t.Fatal("untrusted write tool")
	}
	x.Mode = "plan"
	req.TrustedBuiltin = true
	if d, fixed := s.configuredPermission(x, req); !fixed || d != harness.RejectOnce {
		t.Fatal("team bypassed plan mode")
	}
}

func TestInstalledEditRequiresExplicitApproval(t *testing.T) {
	p := harness.PermissionRequest{ToolName: "skill_edit", Arguments: json.RawMessage(`{"action":"apply","edit_id":"fixed"}`)}
	for _, mode := range []harness.PermissionMode{harness.PermissionModeOff, harness.PermissionModeAll, harness.PermissionModeDangerous} {
		s := &Service{PermissionMode: mode, decisions: map[string]harness.PermissionDecision{}}
		x := harness.Session{ID: "session", ApprovalMode: harness.ApprovalAllowAlways}
		if d, handled := s.configuredPermission(x, p); handled {
			t.Fatalf("auto-approved %s: %s", mode, d)
		}
		calls := 0
		for i := 0; i < 2; i++ {
			_, err := s.executionPermission(context.Background(), "owner", x, p, func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
				calls++
				return harness.AllowAlways, nil
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		if calls != 2 || len(s.decisions) != 0 {
			t.Fatal("cached explicit edit approval")
		}
		x.Mode = "plan"
		if d, handled := s.configuredPermission(x, p); !handled || d != harness.RejectOnce {
			t.Fatal("plan edit allowed")
		}
	}
}
