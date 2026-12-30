package permissionreview_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	pr "github.com/omengye/deerflow-acp/go-harness/internal/permissionreview"
	"github.com/omengye/deerflow-acp/go-harness/internal/session"
)

// Redacted reproductions of eight initial prompts and three follow-up calls.
// These are parser inputs, never commands to run. No credentials, live
// endpoints, original source or user paths belong in this fixture.
func TestDesktopAutoSessionPrompts(t *testing.T) {
	x := harness.Session{CWD: t.TempDir(), ApprovalMode: harness.ApprovalAuto}
	if err := os.Mkdir(filepath.Join(x.CWD, "demo"), 0700); err != nil {
		t.Fatal(err)
	}
	ctx := session.WithLocalDocuments(t.Context())
	const batch = `@'
@echo off
chcp 65001 >nul
node app.cjs --login
'@ | Set-Content login.cmd -Encoding ASCII`
	for _, tc := range []struct {
		name, cmd             string
		reviewable, sensitive bool
	}{
		{"fetch_and_filter", `Set-Location demo; curl.exe -fsSL -x http://proxy.invalid https://example.invalid/setup -o info.txt; Get-Content info.txt -TotalCount 3; cli sub command --help | Select-Object -First 20; cli --help | Select-String 'shutdown|stop'`, true, false},
		{"credential_header", `Set-Location demo; @'
const headers = { Authorization: 'fixture' }
'@ | Set-Content app.cjs; node app.cjs --check`, false, true},
		{"rewrite_then_execute", `$v='demo'; Set-Location demo; (Get-Content -Raw -Encoding UTF8 app.cjs).Replace('old','new') | Set-Content -Encoding UTF8 app.cjs; node app.cjs --check`, false, false},
		{"dynamic_calls_then_batch", `$cli=Get-Content -Raw tool.txt; & $cli start; & $cli status; Set-Location demo; ` + batch, false, false},
		{"inspect", `Set-Location demo; Format-Hex login.cmd; Get-Content app.cjs -Encoding UTF8; (Get-Command node.exe).Source; node -p "[process.cwd(),require('os').homedir()]"; Get-Command python | Select-Object Source`, true, false},
		{"unseen_script", `Set-Location demo; node app.cjs --login 2>&1; & "python.exe" -c "print('done')"`, false, false},
		{"edit_and_check", `Set-Location demo; ` + batch + `; Add-Content info.txt 'demo' -Encoding ASCII; $s=Get-Content app.cjs -Raw -Encoding UTF8; $s=$s.Replace("first",@'
const home = require('os').homedir()
'@).Replace('second','new'); $s=$s.Substring(0,$s.IndexOf('last'))+@'
console.log('use login.cmd');
'@; Set-Content app.cjs $s -Encoding UTF8; node --check app.cjs; node -p "require('fs').readFileSync('login.cmd','utf8').split('sample').length"; Get-Content info.txt`, true, false},
		{"executable_stdin", `Set-Location demo; node --check app.cjs; @'
import subprocess
child = subprocess.Popen(['cmd.exe', '/c', 'login.cmd'])
child.kill()
'@ | & 'python.exe' -`, false, false},
		{"inline_node_eval", `Set-Location demo; @'
let code=require('fs').readFileSync('app.cjs','utf8').replace('old','new'); eval(code)
'@ | node`, false, false},
		{"inline_node_rewrite", `$ErrorActionPreference='Stop'; Set-Location demo; @'
let code=require('fs').readFileSync('app.cjs','utf8').replace('root','process.cwd()').replace(/demo/g,'test'); eval(code)
'@ | node`, false, false},
		{"inline_node_after_check", `$ErrorActionPreference='Stop'; Set-Location demo; node --check app.cjs; @'
const fs=require('fs'), cp=require('child_process'); const code=fs.readFileSync('app.cjs','utf8').replace('old','new'); const result=cp.spawnSync(process.execPath,['-e',code],{encoding:'utf8'}); console.log(result.status)
'@ | node`, false, false},
		{"read_script_select_string", `$ProgressPreference='SilentlyContinue'; Set-Location demo; Get-Content startup.log -Tail 12; try{Invoke-RestMethod http://127.0.0.1:16174/health -TimeoutSec 3 | Select-Object status}catch{'offline'}; Get-Content app.cjs -Encoding UTF8 | Select-String 'alias|prompt|list'`, true, false},
		{"direct_driver_multi_call", `$ProgressPreference='SilentlyContinue'; $env:USERPROFILE='C:\Users\demo'; $c="$env:USERPROFILE\AppData\Local\Programs\Tool\driver.exe"; ('{}' | & $c check_permissions | ConvertFrom-Json).level; $w='{}' | & $c list_windows | ConvertFrom-Json`, true, false},
		{"direct_driver_single_call", `$ProgressPreference='SilentlyContinue'; $env:USERPROFILE='C:\Users\demo'; $c="$env:USERPROFILE\AppData\Local\Programs\Tool\driver.exe"; ('{}' | & $c get_window_state | ConvertFrom-Json).tree`, true, false},
		{"powershell_member_key", `[Environment]::GetEnvironmentVariables('User').GetEnumerator() | Where-Object { $_.Key -match 'DEMO|BUILD' } | Select-Object Key | Format-Table -AutoSize`, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, _ := json.Marshal(map[string]string{"script": tc.cmd})
			p := harness.PermissionRequest{ToolName: "execute", TrustedBuiltin: true, Arguments: raw}
			if harness.ToolRisk(p, x.CWD, "") != harness.RiskHigh || harness.TeamToolRisk(p, x.CWD, "") != harness.RiskHigh {
				t.Fatal("unexpected unconditional approval")
			}
			if err := session.CheckShellDocuments(ctx, x, p); err != nil {
				t.Fatalf("unexpected document denial after approval: %v", err)
			}
			eligible := pr.Eligible(x, harness.PermissionModeAuto, p, "")
			if pr.Sensitive(raw) != tc.sensitive || eligible == tc.sensitive {
				t.Fatalf("sensitive=%t eligible=%t", pr.Sensitive(raw), eligible)
			}
			if eligible {
				op, ready := pr.OperationFor(x, p, nil)
				if ready != tc.reviewable || string(op.Arguments) != string(raw) {
					t.Fatalf("ready=%t, expected %t or original arguments lost", ready, tc.reviewable)
				}
			}
		})
	}
}
