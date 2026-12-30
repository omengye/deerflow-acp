package harness

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestPresentationPathRestrictionsDoNotExpandAllow(t *testing.T) {
	dir := t.TempDir()
	p := PermissionRequest{ToolName: "present_files", TrustedBuiltin: true, Arguments: json.RawMessage(`{"paths":["report.txt","/mnt/user-data/outputs/two.txt"]}`)}
	for _, action := range []PermissionAction{PermissionActionDeny, PermissionActionAsk} {
		rules := PermissionRuleSet{{Tool: p.ToolName, Action: action, PathPattern: ".deerflow/outputs/two.txt"}}
		if got, _, ok := rules.Evaluate(p, dir); !ok || got != action {
			t.Fatalf("missing %s on second file: %s", action, got)
		}
	}
	allow := PermissionRuleSet{{Tool: p.ToolName, Action: PermissionActionAllow, PathPattern: "**"}}
	if _, _, ok := allow.Evaluate(p, dir); ok {
		t.Fatal("created an implicit grant from a path glob")
	}
	allow[0].PathPattern = ""
	if got, _, ok := allow.Evaluate(p, dir); !ok || got != PermissionActionAllow {
		t.Fatal("lost explicit tool rule")
	}
}

func TestPermissionRulePrecedenceDenyOverAskOverAllow(t *testing.T) {
	rules := PermissionRuleSet{
		{Action: PermissionActionAllow, Tool: "bash", CommandPrefix: "git"},
		{Action: PermissionActionAsk, Tool: "bash", CommandPrefix: "git push"},
		{Action: PermissionActionDeny, Tool: "bash", CommandPattern: `git\s+push\s+.*--force`},
	}
	if err := rules.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	req := func(cmd string) PermissionRequest {
		raw, _ := json.Marshal(map[string]string{"command": cmd})
		return PermissionRequest{ToolName: "bash", TrustedBuiltin: true, Arguments: raw}
	}

	if action, _, ok := rules.Evaluate(req("git status"), ""); !ok || action != PermissionActionAllow {
		t.Fatalf("git status expected allow, got %q ok=%v", action, ok)
	}
	if action, _, ok := rules.Evaluate(req("git push origin main"), ""); !ok || action != PermissionActionAsk {
		t.Fatalf("git push expected ask, got %q ok=%v", action, ok)
	}
	if action, _, ok := rules.Evaluate(req("git push --force origin main"), ""); !ok || action != PermissionActionDeny {
		t.Fatalf("git push --force expected deny, got %q ok=%v", action, ok)
	}
}

func TestPermissionRulesHonorMCPFieldCasing(t *testing.T) {
	rules := PermissionRuleSet{
		{Action: PermissionActionAllow, Tool: "mcp:fixture/read"},
		{Action: PermissionActionAsk, PathPattern: "**/.env"},
	}
	for raw, want := range map[string]PermissionAction{
		`{"Path":"readme"}`:               PermissionActionAllow,
		`{"Path":".env"}`:                 PermissionActionAsk,
		`{"Path":"readme","path":".env"}`: PermissionActionDeny,
	} {
		got, _, _ := rules.Evaluate(PermissionRequest{MCPServer: "fixture", MCPTool: "read", Arguments: json.RawMessage(raw)}, "")
		if got != want {
			t.Errorf("%s: got %q, want %q", raw, got, want)
		}
	}
}

func TestPermissionRuleAllowBlocksCompoundShellInjection(t *testing.T) {
	rules := PermissionRuleSet{
		{Action: PermissionActionAllow, Tool: "bash", CommandPrefix: "git status"},
		{Action: PermissionActionDeny, Tool: "bash", CommandPattern: `rm\s+-rf`},
	}
	for _, cmd := range []string{
		"git status && whoami",
		"git status; calc",
		"git status | cat",
		"git status $(whoami)",
	} {
		raw, _ := json.Marshal(map[string]string{"command": cmd})
		action, _, ok := rules.Evaluate(PermissionRequest{ToolName: "bash", Arguments: raw}, "")
		if ok && action == PermissionActionAllow {
			t.Fatalf("compound command %q must not match Allow rule", cmd)
		}
	}
	// Deny rules MUST still match compound commands.
	raw, _ := json.Marshal(map[string]string{"command": "git status && rm -rf /tmp/foo"})
	if action, _, ok := rules.Evaluate(PermissionRequest{ToolName: "bash", Arguments: raw}, ""); !ok || action != PermissionActionDeny {
		t.Fatalf("compound command with rm -rf expected deny, got %q ok=%v", action, ok)
	}
}

func TestPermissionRulePathGlobAndMCPMatching(t *testing.T) {
	rules := PermissionRuleSet{
		{Action: PermissionActionDeny, PathPattern: "**/.env"},
		{Action: PermissionActionAllow, Tool: "write_file", PathPattern: "docs/**/*.md"},
		{Action: PermissionActionAllow, Tool: "mcp:github/*"},
		{Action: PermissionActionAsk, Tool: "mcp:github/delete_repo"},
	}
	if err := rules.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	ws := filepath.Join(t.TempDir(), "proj")

	envArgs, _ := json.Marshal(map[string]string{"path": "config/.env"})
	if action, _, ok := rules.Evaluate(PermissionRequest{ToolName: "write_file", Arguments: envArgs}, ws); !ok || action != PermissionActionDeny {
		t.Fatalf("expected deny for .env, got %q ok=%v", action, ok)
	}

	docArgs, _ := json.Marshal(map[string]string{"path": filepath.Join(ws, "docs", "notes", "plan.md")})
	if action, _, ok := rules.Evaluate(PermissionRequest{ToolName: "write_file", Arguments: docArgs}, ws); !ok || action != PermissionActionAllow {
		t.Fatalf("expected allow for docs markdown, got %q ok=%v", action, ok)
	}

	mcpRead := PermissionRequest{ToolName: "mcp_github_get_issue", MCPServer: "github", MCPTool: "get_issue"}
	if action, _, ok := rules.Evaluate(mcpRead, ws); !ok || action != PermissionActionAllow {
		t.Fatalf("expected allow for mcp:github/get_issue, got %q ok=%v", action, ok)
	}

	mcpDel := PermissionRequest{ToolName: "mcp_github_delete_repo", MCPServer: "github", MCPTool: "delete_repo"}
	if action, _, ok := rules.Evaluate(mcpDel, ws); !ok || action != PermissionActionAsk {
		t.Fatalf("expected ask override for mcp:github/delete_repo, got %q ok=%v", action, ok)
	}
}

func TestSensitiveWorkspaceDetection(t *testing.T) {
	if runtime.GOOS == "windows" {
		if sensitive, _ := IsSensitiveWorkspace(`C:\`); !sensitive {
			t.Fatalf("expected C:\\ to be sensitive")
		}
		if sensitive, _ := IsSensitiveWorkspace(`C:\Windows\System32`); !sensitive {
			t.Fatalf("expected Windows system directory to be sensitive")
		}
	} else {
		if sensitive, _ := IsSensitiveWorkspace(`/`); !sensitive {
			t.Fatalf("expected / to be sensitive")
		}
		if sensitive, _ := IsSensitiveWorkspace(`/etc`); !sensitive {
			t.Fatalf("expected /etc to be sensitive")
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if sensitive, _ := IsSensitiveWorkspace(home); !sensitive {
			t.Fatalf("expected home root %q to be sensitive", home)
		}
		sub := filepath.Join(home, "Projects", "demo")
		if sensitive, _ := IsSensitiveWorkspace(sub); sensitive {
			t.Fatalf("expected personal project subdir %q not to be sensitive", sub)
		}
	}
}

func TestPermissionRulesConstrainExistingDesktopGitPresets(t *testing.T) {
	for _, sub := range []string{"diff", "log", "status"} {
		rules := PermissionRuleSet{{ID: "default-allow-git-" + sub, Action: PermissionActionAllow, Tool: "bash", CommandPrefix: "git " + sub}}
		for _, suffix := range []string{"", " --output=report.txt", " (example)", " --short", "\n"} {
			raw, _ := json.Marshal(map[string]string{"command": "git " + sub + suffix})
			action, _, _ := rules.Evaluate(PermissionRequest{ToolName: "bash", Arguments: raw}, "")
			if (action == PermissionActionAllow) != (sub == "status" && suffix == "") {
				t.Errorf("git %s%q: got %q", sub, suffix, action)
			}
		}
	}
}

func TestPermissionRulesFailClosedOnAmbiguousArguments(t *testing.T) {
	rules := PermissionRuleSet{{Action: PermissionActionAllow, Tool: "*"}}
	for _, raw := range []string{
		`{"command":"first","Command":"second"}`, `{"command":"first","\u0063ommand":"second"}`,
		`{"command":"first","script":"second"}`, `{"path":"a","Path":".env"}`, `{"path":"a","path":".env"}`,
		`{"command":"first"}{}`, `{"command":`,
	} {
		action, _, ok := rules.Evaluate(PermissionRequest{ToolName: "bash", Arguments: json.RawMessage(raw)}, "")
		if !ok || action != PermissionActionDeny {
			t.Errorf("ambiguous arguments %s were not denied: %q", raw, action)
		}
	}
}
