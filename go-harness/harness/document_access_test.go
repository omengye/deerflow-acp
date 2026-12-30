package harness

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func documentRequest(tool, key, value string) PermissionRequest {
	args, _ := json.Marshal(map[string]string{key: value})
	return PermissionRequest{ToolName: tool, TrustedBuiltin: true, Arguments: args}
}

func TestSelectStringBindsPatternSeparatelyFromDocumentPaths(t *testing.T) {
	cwd := t.TempDir()
	for _, cmd := range []string{
		`curl.exe -sSI https://example.invalid | Select-String 'HTTP/|location:|content-type'`,
		`ffmpeg.exe -i sample.mp4 -f null - 2>&1 | ForEach-Object {$_.ToString()} | Select-String 'Duration|Stream #0:|frame=|Error'`,
		`"input" | sls -CaseSensitive -SimpleMatch 'C:\pattern:only' | Select-String -Pattern 'other:regex'`,
		`Select-String -InputObject 'name:value' -Pattern 'value'`,
		`"input" | sls -Pattern:'name:|value'`,
	} {
		if refs := documentRequest("execute", "script", cmd).DocumentAccesses(); len(refs) != 0 {
			t.Errorf("phantom documents for %q: %+v", cmd, refs)
		}
	}
	rules := PermissionRuleSet{{Action: PermissionActionDeny, Tool: "read_file", PathPattern: "private.txt"}}
	for _, cmd := range []string{
		`Select-String 'HTTP/|location:' private.txt`,
		`Select-String -Path private.txt 'name:value'`,
		`Select-String -LiteralPath private.txt -Pattern 'x:y'`,
		`Select-String -Pattern 'x:y' -Path private.txt`,
		`Select-String private.txt -Pattern 'x:y'`,
		`Select-String private.txt -Patt 'x:y'`,
		`sls -LP 'private.txt' 'x:y'`,
		`sls -PSPath:private.txt 'x:y'`,
		`sls -Path:'private.txt' -Pattern:'x:y'`,
		`Select-String -Quiet 'x:y' -LiteralPath private.txt`,
		`sls 'x:y' private.txt | Select-String -Pattern 'output'`,
		`Get-Content private.txt | Select-String 'input:nil'`,
	} {
		p := documentRequest("execute", "script", cmd)
		if refs := p.DocumentAccesses(); len(refs) != 1 || refs[0].Write || refs[0].Path != "private.txt" {
			t.Errorf("missing path for %q: %+v", cmd, refs)
		}
		if a, _, _ := rules.Evaluate(p, cwd); a != PermissionActionDeny {
			t.Errorf("read policy lost for %q", cmd)
		}
	}
	for _, cmd := range []string{`Select-String -Pattern`, `Select-String -Quiet`, `Select-String 'abc' -Path`, `Select-String 'abc' $unknown`} {
		if _, uncertain := shellDocuments(cmd); !uncertain {
			t.Errorf("missing review for %q", cmd)
		}
	}
}

func TestDocumentRelativeEscapesRequireReview(t *testing.T) {
	cwd := t.TempDir()
	for _, path := range []string{"../outside.txt", "../../../../etc/hosts", `\Windows\System32\drivers\etc\hosts`, `C:secret.txt`, `C:notes.txt`, `..\outside.txt`} {
		for _, tool := range []string{"read_file", "write_file", "edit_file", "str_replace"} {
			p := documentRequest(tool, "path", path)
			if ToolRisk(p, cwd, "") != RiskHigh || TeamToolRisk(p, cwd, "") != RiskHigh {
				t.Errorf("relative escape allowed: %s %q", tool, path)
			}
		}
	}
}

func TestDocumentAmbiguousShellRequiresReview(t *testing.T) {
	cwd := t.TempDir()
	for _, cmd := range []string{
		`bash -c 'source /outside/evil.sh'`,
		`sh -c ". /outside/evil.sh"`,
		`source ./helper`,
		`. ./helper`,
		`Set-Content -Path:output.ps1 'text'`,
		`Set-Content -Path:report.txt 'text'`,
		`Set-Content -Val 'text' -Pa output.ps1`,
		`Set-Content -Val 'text' -Pa report.txt`,
		`Set-Content -LiteralPath report.txt -Encoding`,
		`Set-Content -LiteralPath report.txt -Encoding -Pa`,
		`cp -t /outside local.txt`,
		`cp --target-directory=/outside local.txt`,
		`bash -ec 'tee output.txt'`,
		`pwsh -Com "Set-Content output.txt 'text'"`,
		`env tee output.txt`,
		`env FLAG=1 tee output.txt`,
	} {
		_, uncertain := shellDocuments(cmd)
		p := documentRequest("bash", "command", cmd)
		q := documentRequest("execute", "script", cmd)
		if !uncertain || ToolRisk(p, cwd, "") != RiskHigh || TeamToolRisk(q, cwd, "") != RiskHigh {
			t.Errorf("uncertain=%t, local=%s, team=%s for %s", uncertain, ToolRisk(p, cwd, ""), TeamToolRisk(q, cwd, ""), cmd)
		}
	}
	for _, cmd := range []string{`bash -c 'source /outside/evil.sh'`, `bash -c "source /outside/evil.sh"`} {
		if !riskyCommand(cmd) {
			t.Errorf("missed quoted source in %s", cmd)
		}
	}
}

func TestDocumentUnambiguousShellStillAutomatic(t *testing.T) {
	cwd := t.TempDir()
	for _, cmd := range []string{
		`cat source.txt`, `echo source.txt`, `git status .`,
		`cat -n source.txt | tee -a report.txt`, `wc -l source.txt`,
		`bash -lc 'cat source.txt'`, `pwsh -NoProfile -Command "Get-Content -Raw -LiteralPath source.txt"`,
		`cp source.txt destination.txt`, `Set-Content -Value 'abc' -Path out.txt -Encoding utf8`,
		`Get-Content 'source.txt' | Out-File -FilePath 'report.txt' -Append`,
	} {
		_, uncertain := shellDocuments(cmd)
		if uncertain || ToolRisk(documentRequest("execute", "script", cmd), cwd, "") != RiskLow {
			t.Errorf("ordinary command needs review: %s", cmd)
		}
	}
	refs, uncertain := shellDocuments("Copy-Item -Destination out.txt -LiteralPath in.txt")
	if uncertain || len(refs) != 2 || !refs[0].Write || refs[1].Write {
		t.Fatalf("named copy directions: %+v, uncertain=%v", refs, uncertain)
	}
}

func TestDocumentApprovalSameRiskAcrossTools(t *testing.T) {
	cwd, dir := t.TempDir(), filepath.Join(t.TempDir(), "outside folder")
	for _, tc := range []struct{ name, risk string }{
		{"source.txt", RiskLow}, {"报告 01.md", RiskLow}, {"data.csv", RiskLow},
		{".env.local", RiskHigh}, {".ssh/config", RiskHigh}, {"access.pem", RiskHigh}, {"private.key", RiskHigh},
		{".git/config", RiskHigh}, {".codex/config.toml", RiskHigh},
	} {
		path := filepath.Join(dir, tc.name)
		for _, call := range []PermissionRequest{
			documentRequest("read_file", "path", path),
			documentRequest("write_file", "path", path),
			documentRequest("edit_file", "path", path),
			documentRequest("str_replace", "path", path),
			documentRequest("bash", "command", "cat '"+path+"'"),
			documentRequest("bash", "command", "printf 'ok' > '"+path+"'"),
			documentRequest("execute", "script", "Get-Content -LiteralPath '"+path+"'"),
			documentRequest("execute", "script", "Set-Content -LiteralPath '"+path+"' -Value 'ok'"),
		} {
			refs := call.DocumentAccesses()
			if len(refs) != 1 || refs[0].Path != path || !refs[0].Outside(cwd) {
				t.Fatalf("missing reference for %s: %+v", call.Arguments, refs)
			}
			for _, risk := range []func(PermissionRequest, string, PermissionAction) string{ToolRisk, TeamToolRisk} {
				if got := risk(call, cwd, ""); got != tc.risk {
					t.Errorf("%s for %s: %s", call.ToolName, tc.name, got)
				}
				if risk(call, cwd, PermissionActionAsk) != RiskHigh {
					t.Error("ignored forced prompt")
				}
			}
		}
	}
	for _, cmd := range []string{"source script.sh", "Get-Content $variable", "echo data > $out", "Set-Content $PROFILE 'hello'", "cat " + filepath.Join(dir, "x") + "; rm old"} {
		if ToolRisk(documentRequest("execute", "script", cmd), cwd, "") != RiskHigh {
			t.Errorf("unsafe command allowed: %s", cmd)
		}
	}
}

func TestDocumentRulesCannotBeBypassedThroughShell(t *testing.T) {
	cwd := t.TempDir()
	read, write := filepath.Join(cwd, "input.txt"), filepath.Join(cwd, "output.txt")
	calls := []PermissionRequest{
		documentRequest("execute", "script", "Get-Content -LiteralPath '"+read+"' | Set-Content -LiteralPath '"+write+"'"),
		documentRequest("bash", "command", "cat '"+read+"' > '"+write+"'"),
		documentRequest("execute", "script", "powershell.exe -Command Get-Content '"+read+"' | Set-Content -LiteralPath '"+write+"'"),
		documentRequest("bash", "command", "/bin/bash -lc \"/bin/cat '"+read+"' | tee '"+write+"'\""),
		documentRequest("execute", "script", "pwsh -NoProfile -Command \"gc '"+read+"' | Out-File -FilePath '"+write+"'\""),
	}
	for _, p := range calls {
		refs := p.DocumentAccesses()
		if len(refs) != 2 || refs[0].Write || !refs[1].Write {
			t.Fatalf("directions: %+v", refs)
		}
		rules := PermissionRuleSet{
			{Action: PermissionActionAllow, Tool: "write_file", PathPattern: "output.txt"},
		}
		if _, _, matched := rules.Evaluate(p, cwd); matched {
			t.Fatal("file allow transferred to an entire script")
		}
		rules = append(rules, PermissionRule{Action: PermissionActionAsk, Tool: "read_file", PathPattern: "input.txt"})
		if a, _, _ := rules.Evaluate(p, cwd); a != PermissionActionAsk {
			t.Fatalf("read rule: %s", a)
		}
		rules = append(rules, PermissionRule{Action: PermissionActionDeny, Tool: "write_file", PathPattern: "output.txt"})
		if a, _, _ := rules.Evaluate(p, cwd); a != PermissionActionDeny {
			t.Fatalf("write rule: %s", a)
		}
	}
}

func TestDocumentAccessesInResolvesRelativeParentInsideWorkspace(t *testing.T) {
	cwd := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cwd, "wechat-hub", "desktop"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(cwd, "wechat-hub", "tools"), 0700); err != nil {
		t.Fatal(err)
	}
	p := documentRequest("execute", "script", `Set-Location wechat-hub/desktop; Get-Content ../tools/prebuild.log -TotalCount 20`)
	refs := p.DocumentAccessesIn(cwd)
	if len(refs) != 1 || refs[0].Path != "wechat-hub/tools/prebuild.log" || refs[0].Write || refs[0].Outside(cwd) {
		t.Fatalf("expected resolved in-workspace path, got %+v", refs)
	}
	// Workspace path rules must still match resolved parent-relative paths.
	rules := PermissionRuleSet{{Action: PermissionActionDeny, Tool: "read_file", PathPattern: "wechat-hub/tools/prebuild.log"}}
	if a, _, _ := rules.Evaluate(p, cwd); a != PermissionActionDeny {
		t.Fatalf("resolved workspace rule bypassed: %s", a)
	}
	// Missing dir or escape past workspace root must stay unresolved/outside.
	missing := documentRequest("execute", "script", `Set-Location missing/desktop; Get-Content ../tools/prebuild.log`)
	if refs := missing.DocumentAccessesIn(cwd); len(refs) != 1 || !refs[0].Outside(cwd) {
		t.Fatalf("missing dir resolved parent path: %+v", refs)
	}
	escape := documentRequest("execute", "script", `Set-Location wechat-hub; Get-Content ../../outside.log`)
	if refs := escape.DocumentAccessesIn(cwd); len(refs) != 1 || !refs[0].Outside(cwd) {
		t.Fatalf("escaping parent path accepted: %+v", refs)
	}
	// Common PowerShell flags on Set-Location and -First on Get-Content.
	withFlags := documentRequest("execute", "script", `Set-Location wechat-hub -ErrorAction Stop; Get-Content .nsh/types/net.d.ts -First 28`)
	if refs := withFlags.DocumentAccessesIn(cwd); len(refs) != 1 || refs[0].Path != ".nsh/types/net.d.ts" {
		t.Fatalf("unexpected refs with common flags: %+v", refs)
	}
	if ToolRisk(withFlags, cwd, "") != RiskLow {
		t.Fatalf("expected RiskLow for Set-Location -ErrorAction Stop + Get-Content -First")
	}
}
