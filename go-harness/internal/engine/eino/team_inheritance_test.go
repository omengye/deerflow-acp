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

func TestTeamPresentationMustBeNamedByRoleToInherit(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		var allow []string
		if explicit {
			allow = []string{"read_file", "present_files"}
		}
		e, err := New(t.Context(), Config{Model: "m", ChatModel: &scriptedModel{}, ToolPolicy: harness.ToolPolicy{Allowlist: []string{"read_file", "present_files"}},
			Subagents: &harness.SubagentsConfig{CustomAgents: map[string]harness.AgentConfig{
				"test-role": {Description: "Test role", SystemPrompt: "Work", Usage: "team_only", Tools: allow},
			}}})
		if err != nil {
			t.Fatal(err)
		}
		p, _, err := e.TeamRolePolicy("test-role")
		if err != nil || !p.Allows("read_file") || p.Allows("present_files") != explicit {
			t.Fatal("host inventory leaked into role", explicit, p, err)
		}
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
	if can("present_files") {
		t.Fatal("read scope alone must not include presentation")
	}
	b.ExtraTools = append(b.ExtraTools, "present_files")
	if !can("present_files") || allowSessionTool(x, host, role, "present_files", false, "docs", "present_files") {
		t.Fatal("only bound native presentation is available")
	}
	b.ReadWorkspace = false
	if can("present_files") {
		t.Fatal("presentation requires workspace read")
	}
	b.ReadWorkspace = true
	role.Denylist = []string{"publish", "bash", "present_files"}
	if mcp("docs") || can("bash") || can("present_files") {
		t.Fatal("ignored role deny")
	}
	role = harness.ToolPolicy{}
	for _, purpose := range []string{"review", "fact_check"} {
		b.StepPurpose = purpose
		if !can("read_file") || !can("web_search") || can("write_file") || can("bash") || can("skill") || can("present_files") || mcp("docs") {
			t.Fatal(purpose)
		}
	}
	b.ExecutionKind = "coordinate"
	if can("read_file") || can("web_search") || can("bash") || mcp("docs") {
		t.Fatal("coordinate used tools")
	}
}
