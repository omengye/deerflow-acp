package service

import "testing"

// The team tool names match what the real daemon showed for send_member, so
// team tool calls are approved without asking the user.
func TestTeamToolNamesMatchTheDaemon(t *testing.T) {
	if !teamTools["mcp_agent_team_send_member_c93df681f8d8fd89"] || len(teamTools) != 6 {
		t.Fatalf("team tool names = %v", teamTools)
	}
}
