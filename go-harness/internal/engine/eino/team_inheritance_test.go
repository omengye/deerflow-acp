package eino

import (
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"testing"
)

func TestTeamRolePolicy(t *testing.T) {
	for _, tc := range []struct {
		name               string
		allow, deny        []string
		read, write, shell bool
	}{
		{"all", nil, nil, true, true, true},
		{"empty", []string{}, nil, false, false, false},
		{"exact", []string{"read_file", "bash"}, nil, true, false, true},
		{"deny", []string{"write_file", "bash"}, []string{"bash"}, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, err := New(t.Context(), Config{Model: "m", ChatModel: &scriptedModel{}, ToolPolicy: harness.ToolPolicy{Denylist: []string{"web_fetch"}}, Subagents: &harness.SubagentsConfig{CustomAgents: map[string]harness.AgentConfig{
				"test-role": {Description: "Test role", SystemPrompt: "Work", Usage: "team_only", Tools: tc.allow, DisallowedTools: tc.deny},
			}}})
			if err != nil {
				t.Fatal(err)
			}
			p, _, err := e.TeamRolePolicy("test-role")
			if err != nil || p.Allows("read_file") != tc.read || p.Allows("write_file") != tc.write || p.Allows("bash") != tc.shell || p.Allows("web_fetch") {
				t.Fatal(p, err)
			}
			if _, _, err = e.TeamRolePolicy("missing"); err == nil {
				t.Fatal("missing role accepted")
			}
		})
	}
}

func TestTeamInheritedScopeAndOrigins(t *testing.T) {
	b := &harness.TeamBinding{BindingID: "b", ResourceIdentity: "trusted", Seat: "worker", ExecutionKind: "work", ReadWorkspace: true, WriteDirectories: []string{"."}, WebTools: []string{"web_search"}, ExtraTools: []string{"bash", "skill"}, MCPServers: []string{"docs"}}
	x := harness.Session{SessionSelection: harness.SessionSelection{Team: b}}
	host, role := harness.ToolPolicy{}, harness.ToolPolicy{}
	can := func(name string) bool { return allowSessionTool(x, host, role, name, true, "", "") }
	mcp := func(server string) bool {
		return allowSessionTool(x, host, role, "mcp_docs_publish", false, server, "publish")
	}
	if !can("write_file") || !can("bash") || !can("skill") || !mcp("docs") || mcp("spoof") || can("task") || can("background_agent") {
		t.Fatal("work scope")
	}
	role.Denylist = []string{"publish", "bash"}
	if mcp("docs") || can("bash") {
		t.Fatal("ignored role deny")
	}
	role = harness.ToolPolicy{}
	for _, purpose := range []string{"review", "fact_check"} {
		b.StepPurpose = purpose
		if !can("read_file") || !can("web_search") || can("write_file") || can("bash") || can("skill") || mcp("docs") {
			t.Fatal(purpose)
		}
	}
	b.ExecutionKind = "coordinate"
	if can("read_file") || can("web_search") || can("bash") || mcp("docs") {
		t.Fatal("coordinate used tools")
	}
}
