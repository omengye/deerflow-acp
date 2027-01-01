package interaction

import (
	"slices"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

// AllowSessionTool tests the host policy before the role. Only authenticated, scope-bound Team
// operations may omit a positive role match. A denial always takes precedence.
func AllowSessionTool(x harness.Session, host, role harness.ToolPolicy, name string, builtin bool, server, original string) bool {
	if !host.Allows(name) || slices.Contains(role.Denylist, name) || x.Coordinates() {
		return false
	}
	if original != "" && (slices.Contains(host.Denylist, original) || slices.Contains(role.Denylist, original)) {
		return false
	}
	b := x.Team
	if b == nil {
		return role.Allows(name)
	}
	if b.BindingID == "" || b.ExecutionKind != "work" {
		return false
	}
	if !builtin && server == "agent-team" && b.ResourceIdentity != "" {
		switch original {
		case "read_team_context", "read_team_result":
			return true
		case "submit_verdict":
			return b.ArtifactRevision != "" && (b.StepPurpose == "review" || b.StepPurpose == "fact_check")
		case "send_member":
			return !b.ReviewOnly() && len(b.DelegateTo) > 0 && role.Allows(name)
		}
		return false
	}
	if !role.Allows(name) {
		return false
	}
	switch name {
	case "read_file", "ls", "list_directory", "search_files", "grep", "glob":
		return builtin && b.ReadWorkspace
	case "write_file", "edit_file", "str_replace":
		return builtin && !b.ReviewOnly() && (len(b.WriteFiles)+len(b.WriteDirectories) > 0)
	case "present_files":
		return builtin && server == "" && host.Allows("read_file") && role.Allows("read_file") &&
			x.TeamDocumentAllowed(false) && slices.Contains(b.ExtraTools, name)
	case "web_search", "web_fetch":
		return builtin && slices.Contains(b.WebTools, name)
	case "move_path", "delete_path", "task", "background_agent", "ask_user_question", "send_member", "submit_verdict", "read_team_result", "read_team_context":
		return false
	case "tool_search", "mcp_discover":
		return !b.ReviewOnly() && (len(b.ExtraTools) > 0 || len(b.MCPServers) > 0)
	}
	if b.ReviewOnly() {
		return false
	}
	if server != "" {
		return !builtin && b.ResourceIdentity != "" && original != "" && server != "agent-team" && (slices.Contains(b.ExtraTools, server+"/"+original) || slices.Contains(b.MCPServers, server))
	}
	return builtin && slices.Contains(b.ExtraTools, name)
}
