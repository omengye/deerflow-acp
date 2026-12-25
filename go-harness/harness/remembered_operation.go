package harness

import "strings"

// RememberedOperation returns only fixed display categories, never command
// text. This metadata is not part of the request or the approval match.
func RememberedOperation(p PermissionRequest) string {
	if !p.TrustedBuiltin || p.MCPServer != "" || p.MCPTool != "" || p.ExternalACPParentID != "" ||
		(p.ToolName != "execute" && p.ToolName != "bash") {
		return ""
	}
	cmd, _, ok := permissionInputs(p)
	if !ok {
		return ""
	}
	if cmd.executable == "" {
		// Do not try to interpret quoted, chained or multiline shell scripts.
		words := strings.Fields(cmd.text)
		if len(words) < 2 || hasCompoundShellSyntax(cmd.text) || (words[0] != "git" && words[0] != "go") {
			return ""
		}
		cmd.executable, cmd.shortName, cmd.args = words[0], words[0], words[1:]
	}
	if len(cmd.args) == 0 || !cmd.ordinaryArgv() {
		return ""
	}
	switch cmd.shortName + " " + cmd.args[0] {
	case "git status":
		return "git_status"
	case "git diff":
		for _, arg := range cmd.args[1:] {
			if arg == "--" {
				break
			}
			if arg == "--stat" {
				return "git_diff_stat"
			}
		}
		return "git_diff"
	case "git log":
		return "git_log"
	case "go test":
		return "go_test"
	}
	return ""
}
