package eino

import (
	"context"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"slices"
	"strings"
	"testing"
)

func TestTeamB07E01E02F01TopLevelRole(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		ctx := context.Background()
		calls := 0
		m := &scriptedModel{stream: func(_ context.Context, _ int, messages []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
			calls++
			if len(messages) == 0 || !strings.Contains(messages[0].Content, "REVIEWER_ROLE") || !strings.Contains(messages[0].Content, "HOST_RULE") {
				t.Errorf("missing role instruction: %v", messages)
			}
			return textStream("ok"), nil
		}}
		cfg := Config{Model: "m", ChatModel: m, Instruction: "HOST_RULE", Subagents: &harness.SubagentsConfig{Enabled: &enabled, CustomAgents: map[string]harness.AgentConfig{
			"review":  {Description: "Read only", SystemPrompt: "REVIEWER_ROLE", Usage: "team_only", Tools: []string{}, Skills: []string{}},
			"default": {Description: "Shared", SystemPrompt: "shared"},
		}}}
		e, err := New(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(e.modelSnapshot().Roles.Names(), "review") {
			t.Fatal("team role exposed")
		}
		req := request("team-top")
		req.Session.Role = "review"
		if _, err = e.ResolveSession(req.Session); err == nil {
			t.Fatal("ordinary session used team-only role")
		}
		req.Session.Team = &harness.TeamBinding{BindingID: "b", ExecutionKind: "work", ScopeID: "s", Seat: "reviewer"}
		req.Session.ApprovalMode = harness.ApprovalTeam
		req.Session, err = e.ResolveSession(req.Session)
		if err != nil {
			t.Fatal(err)
		}
		if req.Session.RoleRevision == "" || req.Session.Model != "m" {
			t.Fatal(req.Session)
		}
		if _, err = e.Run(ctx, req, nil, allowTool); err != nil || calls != 1 {
			t.Fatalf("run %v, calls=%d", err, calls)
		}
		req.Session.RoleRevision = "changed"
		if _, err = e.Run(ctx, req, nil, allowTool); err == nil || calls != 1 {
			t.Fatal("ran with stale role")
		}
	}
}

func TestTeamB01B02B03G03ToolOrigins(t *testing.T) {
	var host harness.ToolPolicy
	strict := harness.ToolPolicy{Allowlist: []string{}}
	x := harness.Session{SessionSelection: harness.SessionSelection{Team: &harness.TeamBinding{BindingID: "b", ResourceIdentity: "resource", ExecutionKind: "work", Seat: "reviewer"}}}
	for _, name := range []string{"read_team_context", "read_team_result"} {
		if !allowSessionTool(x, host, strict, "alias", false, "agent-team", name) || allowSessionTool(x, host, strict, "alias", false, "other", name) {
			t.Fatal(name)
		}
		if allowSessionTool(x, harness.ToolPolicy{Denylist: []string{name}}, strict, "alias", false, "agent-team", name) {
			t.Fatal("ignored host deny")
		}
	}
	if allowSessionTool(x, host, strict, "alias", false, "agent-team", "submit_verdict") {
		t.Fatal("unassigned")
	}
	x.Team.StepPurpose, x.Team.ArtifactRevision = "review", "r1"
	if !allowSessionTool(x, host, strict, "alias", false, "agent-team", "submit_verdict") {
		t.Fatal("review denied")
	}
	x.Team.ExecutionKind = "coordinate"
	if allowSessionTool(x, host, strict, "alias", false, "agent-team", "read_team_context") {
		t.Fatal("coordinate access")
	}
}
