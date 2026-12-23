package runtime

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestTeamPermissionUsesTheBoundMCPOrigin(t *testing.T) {
	x := harness.Session{ApprovalMode: harness.ApprovalTeam}
	for _, name := range []string{"send_member", "read_team_context", "read_team_result"} {
		req := harness.PermissionRequest{ToolName: "renamed", MCPServer: "agent-team", MCPTool: name}
		if decision, fixed := configuredPermission(x, req); fixed {
			t.Fatalf("coordinator did not receive %s: %s", name, decision)
		}
	}
	for _, req := range []harness.PermissionRequest{
		{ToolName: "mcp_agent_team_send_member_old"},
		{ToolName: "mcp_agent_team_send_member_old", MCPServer: "other", MCPTool: "send_member"},
		{MCPServer: "agent-team", MCPTool: "other"},
	} {
		if d, fixed := configuredPermission(x, req); !fixed || d != harness.RejectOnce {
			t.Fatalf("unexpected decision for %+v: %s", req, d)
		}
	}
	x.Mode = "plan"
	if d, fixed := configuredPermission(x, harness.PermissionRequest{MCPServer: "agent-team", MCPTool: "send_member"}); !fixed || d != harness.RejectOnce {
		t.Fatal("team delegation in plan mode")
	}
}

func TestTeamToolsRoutesRestrictedCallsToTheCoordinator(t *testing.T) {
	s := &Service{PermissionMode: harness.PermissionModeFullAccess}
	x := harness.Session{ID: "member", ApprovalMode: harness.ApprovalTeamTools}
	calls := 0
	for _, req := range []harness.PermissionRequest{
		{ToolName: "bash", TrustedBuiltin: true},
		{ToolName: "web_search", TrustedBuiltin: true},
		{ToolName: "notify", MCPServer: "messages", MCPTool: "notify"},
	} {
		for i := 0; i < 2; i++ {
			d, err := s.executionPermission(t.Context(), "owner", x, req, func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
				calls++
				if i == 1 {
					return harness.RejectOnce, nil
				}
				return harness.AllowOnce, nil
			})
			if err != nil || (i == 0 && d != harness.AllowOnce) || (i == 1 && d != harness.RejectOnce) {
				t.Fatalf("%s call %d: %v, %v", req.ToolName, i, d, err)
			}
		}
	}
	if calls != 6 || len(s.decisions) != 0 {
		t.Fatal("team decision was cached or skipped")
	}
	if d, fixed := s.configuredPermission(x, harness.PermissionRequest{ToolName: "read_file", TrustedBuiltin: true}); !fixed || d != harness.AllowOnce {
		t.Fatal("baseline workspace read required a profile grant")
	}
	if _, fixed := s.configuredPermission(x, harness.PermissionRequest{ToolName: "read_file", MCPServer: "other"}); fixed {
		t.Fatal("MCP tool bypassed the coordinator using a built-in name")
	}
	x.Mode = "plan"
	if d, fixed := s.configuredPermission(x, harness.PermissionRequest{ToolName: "bash", TrustedBuiltin: true}); !fixed || d != harness.RejectOnce {
		t.Fatal("plan mode allowed command execution")
	}
}

func TestTeamLocalApprovalOverrides(t *testing.T) {
	s := &Service{PermissionMode: harness.PermissionModeAuto, PermissionRules: harness.PermissionRuleSet{
		{Tool: "bash", Action: harness.PermissionActionDeny, CommandPattern: "^blocked"},
		{Tool: "execute", Action: harness.PermissionActionAsk, CommandPattern: "^confirm"},
		{Tool: "skill_run", Action: harness.PermissionActionAsk, PathPattern: "**/review.py"},
	}}
	x := harness.Session{ID: "dev", CWD: t.TempDir(), ApprovalMode: harness.ApprovalTeamTools}
	for _, tc := range []struct {
		name, tool, args   string
		force, human, deny bool
	}{
		{"date", "execute", `{"script":"Get-Date"}`, false, false, false},
		{"shell", "bash", `{"command":"go test ./..."}`, false, false, false},
		{"weather", "skill_run", `{"action":"run","path":"scripts/weather.py"}`, false, true, false},
		{"force", "execute", `{"script":"Get-Date"}`, true, true, false},
		{"ask", "execute", `{"script":"confirm"}`, false, true, false},
		{"alias-ask", "bash", `{"command":"confirm"}`, false, true, false},
		{"ask-skill", "skill_run", `{"path":"scripts/review.py"}`, false, true, false},
		{"secret-write", "skill_run", `{"secret_plan":{"write":["token"]}}`, false, true, false},
		{"deny", "bash", `{"command":"blocked"}`, false, false, true},
		{"alias-deny", "execute", `{"script":"blocked"}`, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := harness.PermissionRequest{ToolName: tc.tool, TrustedBuiltin: true, Arguments: json.RawMessage(tc.args), RequiresHuman: tc.force}
			calls := 0
			for i := 0; i < 2; i++ {
				d, key, err := s.choosePermission(t.Context(), "team", x, req, func(_ context.Context, p harness.PermissionRequest) (harness.PermissionDecision, error) {
					calls++
					if (p.Risk == harness.RiskHigh) != tc.human || p.RequiresHuman != tc.force || !p.OnceOnly {
						t.Fatalf("human=%t once=%t", p.RequiresHuman, p.OnceOnly)
					}
					return harness.AllowOnce, nil
				})
				if err != nil || key != nil || tc.deny && (d != harness.RejectOnce || calls != 0) || !tc.deny && (d != harness.AllowOnce || calls != i+1) {
					t.Fatalf("decision=%s calls=%d cache=%t err=%v", d, calls, key != nil, err)
				}
			}
		})
	}
}

func TestTeamSessionEnforcesOneUseWithHostApprovalsOff(t *testing.T) {
	s := &Service{PermissionMode: harness.PermissionModeFullAccess}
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
	for _, mode := range []harness.PermissionMode{harness.PermissionModeFullAccess, harness.PermissionModeAsk, harness.PermissionModeAuto} {
		s := &Service{PermissionMode: mode}
		x := harness.Session{ID: "session", ApprovalMode: harness.ApprovalAuto}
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
