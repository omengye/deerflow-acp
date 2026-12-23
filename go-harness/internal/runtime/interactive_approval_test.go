package runtime

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestInteractiveApprovalMatrix(t *testing.T) {
	cwd := t.TempDir()
	for _, host := range []harness.PermissionMode{harness.PermissionModeAsk, harness.PermissionModeAuto, harness.PermissionModeFullAccess} {
		s := &Service{PermissionMode: host, PermissionRules: harness.PermissionRuleSet{
			{Tool: "bash", CommandPrefix: "blocked", Action: harness.PermissionActionDeny},
			{Tool: "bash", CommandPrefix: "confirm", Action: harness.PermissionActionAsk},
			{Tool: "bash", CommandPrefix: "git status", Action: harness.PermissionActionAllow},
			{Tool: "mcp:catalog/query", Action: harness.PermissionActionAllow},
		}}
		for _, c := range []struct {
			name, tool, input string
			high, deny        bool
		}{
			{"read", "read_file", `{"path":"README.md"}`, false, false},
			{"write", "write_file", `{"path":"src/a.go","content":"ok"}`, false, false},
			{"sensitive file", "read_file", `{"path":"config/.env.local"}`, true, false},
			{"PowerShell", "execute", `{"script":"Get-ChildItem -File | Select-Object -First 10"}`, false, false},
			{"Bash", "bash", `{"command":"go test ./... && git status"}`, false, false},
			{"PowerShell command", "execute", `{"script":"pwsh -Command Get-Date; $env:GOCACHE"}`, false, false},
			{"Bash command", "bash", `{"command":"bash -c 'ls -la'"}`, false, false},
			{"environment credential", "execute", `{"script":"Write-Output $env:DEERFLOW_SECRET_OUT"}`, true, false},
			{"chained delete", "bash", `{"command":"git status && rm -rf dist"}`, true, false},
			{"wrapped delete", "execute", `{"script":"powershell.exe -Command 'Remove-Item tmp'"}`, true, false},
			{"encoded", "execute", `{"script":"pwsh -EncodedCommand example"}`, true, false},
			{"safe rule", "bash", `{"command":"git status"}`, false, false},
			{"dangerous rule", "execute", `{"script":"confirm this"}`, true, false},
			{"denied alias", "execute", `{"script":"blocked command"}`, false, true},
			{"installed compiler", "execute", `{"script":"& 'D:\\Program Files\\Go\\bin\\go.exe' test ./..."}`, false, false},
			{"installed program sensitive arguments", "execute", `{"script":"& 'D:\\Program Files\\Git\\bin\\git.exe' push origin main"}`, true, false},
			{"installed program protected output", "execute", `{"script":"& 'D:\\Program Files\\Go\\bin\\go.exe' version > 'C:\\Program Files\\version.txt'"}`, true, false},
			{"PowerShell profile", "execute", `{"script":"Set-Content $PROFILE example"}`, true, false},
			{"registry", "execute", `{"script":"Set-ItemProperty HKCU:\\Software\\Fixture -Name A -Value B"}`, true, false},
			{"redirect sensitive", "bash", `{"command":"echo foo>.env"}`, true, false},
			{"redirect outside", "bash", `{"command":"echo foo>'../foo'"}`, true, false},
			{"redirect workspace", "bash", `{"command":"echo ok > report.txt"}`, false, false},
			{"git list", "bash", `{"command":"git branch --list"}`, false, false},
			{"git branch delete", "bash", `{"command":"git branch -D old"}`, true, false},
			{"candidate", "skill_manage", `{"action":"get"}`, false, false},
			{"push", "bash", `{"command":"git -C repo push origin main"}`, true, false},
			{"remove", "execute", `{"script":"Remove-Item .\\out.txt"}`, true, false},
			{"vault", "secret_manage", `{"action":"delete"}`, true, false},
			{"skill", "skill_edit", `{"action":"apply"}`, true, false},
			{"MCP trusted", "query", `{}`, false, false},
			{"MCP unknown", "publish", `{}`, true, false},
		} {
			t.Run(string(host)+"/"+c.name, func(t *testing.T) {
				p := harness.PermissionRequest{TrustedBuiltin: true, ToolName: c.tool, Arguments: json.RawMessage(c.input)}
				if c.tool == "query" || c.tool == "publish" {
					p.TrustedBuiltin = false
					p.MCPServer = "catalog"
					p.MCPTool = c.tool
				}
				for _, mode := range []string{harness.ApprovalAsk, harness.ApprovalAuto, harness.ApprovalFullAccess} {
					x := harness.Session{ID: "s", CWD: cwd, ApprovalMode: mode}
					prompts := 0
					for i := 0; i < 2; i++ {
						got, pending, err := s.choosePermission(t.Context(), "o", x, p, func(_ context.Context, live harness.PermissionRequest) (harness.PermissionDecision, error) {
							if live.CanRememberWorkspace || live.CanRefreshSecrets {
								t.Fatal("unsafe persistent approval option")
							}
							prompts++
							return harness.AllowOnce, nil
						})
						want := harness.AllowOnce
						if c.deny {
							want = harness.RejectOnce
						}
						if err != nil || got != want {
							t.Fatalf("%s: got %s err=%v pending=%v", mode, got, err, pending != nil)
						}
					}
					n := 0
					if !c.deny && (mode == harness.ApprovalAsk || mode == harness.ApprovalAuto && c.high) {
						n = 2
					}
					if prompts != n {
						t.Fatalf("%s prompts %d, want %d", mode, prompts, n)
					}
				}
			})
		}
	}
}

func TestDesktopAutoDefaultAndModeIsolation(t *testing.T) {
	s := newSessionTestService(t)
	x, err := s.NewSession(WithWorkspaceApprovals(t.Context()), "local", t.TempDir())
	if err != nil || x.ApprovalMode != harness.ApprovalAuto {
		t.Fatal(x.ApprovalMode, err)
	}
	for _, mode := range []string{harness.ApprovalFullAccess, harness.ApprovalAsk, harness.ApprovalAuto} {
		if _, err = s.SetConfigOption(t.Context(), "local", x.ID, "approval", mode); err != nil {
			t.Fatal(err)
		}
		saved, err := s.Store.Session(t.Context(), x.ID)
		if err != nil || saved.ApprovalMode != mode {
			t.Fatal(saved.ApprovalMode, err)
		}
		saved.Mode = "plan"
		wantRead := harness.AllowOnce
		if mode == harness.ApprovalAsk {
			wantRead = ""
		}
		if d, _ := s.configuredPermission(saved, harness.PermissionRequest{TrustedBuiltin: true, ToolName: "read_file"}); d != wantRead {
			t.Fatalf("%s plan read: %s", mode, d)
		}
		if d, _ := s.configuredPermission(saved, harness.PermissionRequest{TrustedBuiltin: true, ToolName: "bash"}); d != harness.RejectOnce {
			t.Fatal("plan escalation", mode)
		}
	}
}
