package eino

import (
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestADKTeamAdmissionKeepsHostAndRoleDenials(t *testing.T) {
	host := harness.ToolPolicy{Denylist: []string{"skill", "task", "write_todos", "read_team_result"}}
	e, err := New(t.Context(), Config{Model: "m", ChatModel: &scriptedModel{}, ToolPolicy: host, Subagents: &harness.SubagentsConfig{CustomAgents: map[string]harness.AgentConfig{
		"strict": {Description: "Review", SystemPrompt: "Review", Usage: "team_only", Tools: []string{}, DisallowedTools: []string{"write_todos", "background_agent", "skill", "read_team_context"}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	req := request("team-role")
	req.Session.Role = "strict"
	req.Session.Team = &harness.TeamBinding{BindingID: "binding", ResourceIdentity: "resource", ExecutionKind: "work", ScopeID: "scope", StepPurpose: "review", ArtifactRevision: "r1", Seat: "reviewer"}
	req.Session.ApprovalMode = harness.ApprovalTeam
	req.Session, err = e.ResolveSession(req.Session)
	if err != nil {
		t.Fatal(err)
	}
	admission, err := e.Admit(&req)
	if err != nil || req.RoleTools == nil {
		t.Fatal(err)
	}
	if err = admission.Policy.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"write_todos", "background_agent", "skill", "task", "read_team_result", "read_team_context"} {
		if allowSessionTool(req.Session, host, *req.RoleTools, "alias", false, "agent-team", name) {
			t.Fatalf("ignored denial %q", name)
		}
	}
	if !allowSessionTool(req.Session, host, *req.RoleTools, "alias", false, "agent-team", "submit_verdict") ||
		allowSessionTool(req.Session, host, *req.RoleTools, "alias", false, "foreign", "submit_verdict") {
		t.Fatal("assignment grant did not require a matching origin")
	}
}
