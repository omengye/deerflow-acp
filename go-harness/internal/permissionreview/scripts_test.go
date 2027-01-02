package permissionreview

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func shellRequest(script string) harness.PermissionRequest {
	raw, _ := json.Marshal(map[string]string{"script": script})
	return harness.PermissionRequest{ToolName: "execute", TrustedBuiltin: true, Arguments: raw}
}

// These fixtures preserve the command structures seen during two local Auto
// tasks. All directories, source, arguments and provider responses are synthetic.
func TestDesktopShellReviewFixtures(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "demo"), 0700); err != nil {
		t.Fatal(err)
	}
	x := harness.Session{CWD: dir, ApprovalMode: "auto"}
	for name, cmd := range map[string]string{
		"help_filter":   `Get-Help sample | Select-String 'shutdown|stop'`,
		"inspect_files": `Set-Location demo; Format-Hex login.cmd; Get-Content app.cjs -Encoding UTF8; (Get-Command node.exe).Source; Get-Command python | Select-Object Source`,
		"inspect_paths": `node -p "[process.cwd(),require('os').homedir()]"`,
		"inspect_fs":    `node -p "require('node:fs').existsSync('info.txt')"`,
		"edit_check":    `$ErrorActionPreference='Stop'; Set-Location demo; $s=Get-Content -Raw app.cjs; $s=$s.Replace('old','new'); Set-Content app.cjs $s -Encoding utf8; node --check app.cjs`,
		"edit_pipeline": `Set-Location demo; (Get-Content -Raw -Encoding UTF8 app.cjs).Replace('old','new') | Set-Content -Encoding UTF8 app.cjs; node --check app.cjs`,
		"edit_and_inspect": `Set-Location demo; @'
chcp 65001 >nul
'@ | Set-Content login.cmd -Encoding ASCII; $s=Get-Content app.cjs -Raw -Encoding UTF8; $s=$s.Replace("old",@'
text
'@).Replace('old','new'); $s=$s.Substring(0,$s.IndexOf('foo'))+@'
text
'@; Set-Content app.cjs $s -Encoding UTF8; node --check app.cjs; node -p "require('fs').readFileSync('login.cmd','utf8').split('demo').length"; Get-Content demo.log`,
		"store_cmd":        "Set-Location demo\n@'\n@echo off\nchcp 65001 >nul\nnode app.cjs\n'@ | Set-Content login.cmd -Encoding ascii\nnode --check app.cjs",
		"many_operands":    `cd demo; Get-Content app.cjs; Get-Content app.cjs; Format-Hex login.cmd; node --check app.cjs; node --check app.cjs; node --check app.cjs`,
		"read_select_str":  `Set-Location demo; Get-Content app.cjs -Encoding UTF8 | Select-String 'alias|prompt|list|run=|addr='`,
		"read_pipe_chain":  `Set-Location demo; Get-Content app.cjs -Encoding UTF8 | Select-String 'alias|prompt' | Select-Object -First 20 | Out-String`,
		"read_foreach_mem": `Set-Location demo; Get-Content app.cjs -Encoding UTF8 | Select-String 'alias|prompt' | ForEach-Object Line`,
		"push_pop_try":     "Get-Content -LiteralPath 'demo/app.cjs' -Raw\nPush-Location -LiteralPath 'demo'\ntry { & go version 2>&1 | Select-Object -First 10 | Out-String } finally { Pop-Location }",
		"direct_var_multi": `$ProgressPreference='SilentlyContinue'; $env:USERPROFILE='C:\Users\demo'; $c="$env:USERPROFILE\AppData\Local\Programs\Cua\cua-driver\bin\cua-driver.exe"; ('{}' | & $c check_permissions | ConvertFrom-Json).integrity_level; $w='{}' | & $c list_windows | ConvertFrom-Json`,
		"direct_var_one":   `$ProgressPreference='SilentlyContinue'; $env:USERPROFILE='C:\Users\demo'; $c="$env:USERPROFILE\AppData\Local\Programs\Cua\cua-driver\bin\cua-driver.exe"; ('{}' | & $c get_window_state | ConvertFrom-Json).tree_markdown`,
	} {
		t.Run(name, func(t *testing.T) {
			p := shellRequest(cmd)
			op, ok := OperationFor(x, p, nil)
			if !ok || len(op.Scripts) != 0 {
				t.Fatalf("non-executed file operands treated as program source: %+v", op)
			}
			reviewer := Reviewer{Generate: func(_ context.Context, b []byte) (string, harness.Usage, error) {
				var data Evidence
				if json.Unmarshal(b, &data) != nil || len(data.Operations) != 1 || string(data.Operations[0].Arguments) != string(p.Arguments) {
					t.Fatal("original command was modified or hidden from reviewer")
				}
				return `[{"id":"1","decision":"ALLOW","reason":"in_scope"}]`, harness.Usage{}, nil
			}}
			v, _, called := reviewer.Review(t.Context(), Evidence{Goal: "Check the sample application", Operations: []Operation{op}})
			if !called || v[0].Decision != Allow {
				t.Fatal(v, called)
			}
		})
	}
}

func TestScriptEvidenceTracksActualExecution(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "demo"), 0700); err != nil {
		t.Fatal(err)
	}
	x := harness.Session{CWD: dir, ApprovalMode: "auto"}
	writes := map[string]string{}
	set := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		writes[name] = Digest(body)
	}
	const script = `const fs = require('node:fs'); console.log(fs.existsSync('info.txt'));`
	app := filepath.Join("demo", "app.cjs")
	set(app, script)
	set("app.cjs", "console.log('other script')")
	for _, cmd := range []string{
		`Set-Location -LiteralPath 'demo'; node app.cjs`,
		`cd demo && node ./app.cjs`,
		`cd demo; node app.cjs 2>&1`,
		`cd demo; node app.cjs ./app.cjs app.cjs ./app.cjs app.cjs`,
		`cd demo; node --check app.cjs; node app.cjs; node ./app.cjs; node app.cjs; node app.cjs; node app.cjs`,
		"Push-Location -LiteralPath 'demo'\ntry { node app.cjs } finally { Pop-Location }",
		"Push-Location -LiteralPath 'demo'\ntry { node app.cjs 2>&1 | Select-Object -First 5 | Out-String } finally { Pop-Location }",
	} {
		op, ok := OperationFor(x, shellRequest(cmd), writes)
		if !ok || len(op.Scripts) != 1 || op.Scripts[app] != script {
			t.Errorf("incorrect pinned script for %s: %v", cmd, op.Scripts)
		}
	}
	for _, cmd := range []string{
		`Set-Location demo; node app.cjs`,
		`cd demo && cmd.exe /c login.cmd`,
		`cd demo; node app.cjs --check`,
		`cd demo; node --CHECK app.cjs`,
		`cd demo; node -C app.cjs`,
		`Get-Content app.cjs | node`,
		`node --require app.cjs --check test.cjs`,
		`node --check app.cjs; node app.cjs`,
	} {
		if _, ok := OperationFor(x, shellRequest(cmd), nil); ok {
			t.Errorf("accepted unseen execution %s", cmd)
		}
	}
	for _, cmd := range []string{
		`Set-Location $unknown; node app.cjs`,
		`cd missing; node app.cjs`,
		`cd ../outside; node app.cjs`,
		`cd demo | node app.cjs`,
		`test -d demo && cd demo; node app.cjs`,
		"Write-Output sample # comment; cd demo\nnode app.cjs",
		`cd file:demo; node app.cjs`,
		`cd demo; node ../app.cjs`,
		`Set-Content app.cjs 'changed'; node app.cjs`,
		`Set-Content -Path app.cjs -Value changed; node app.cjs`,
		`(Get-Content app.cjs -Raw).Replace('old','new') | Set-Content app.cjs; node app.cjs`,
		`node -p "eval(require('fs').readFileSync('login.cmd','utf8'))"`,
		`node -p "require('fs').readFileSync('../login.cmd','utf8').split('demo').length"`,
		`node -p "require('fs').readFileSync('login.cmd','utf8').split(run()).length"`,
		`node app.cjs.bak`,
		`node $target`,
		`node "$target"`,
		`cmd.exe /c $path`,
		`& $unknown`,
		`& ($name + '.exe')`,
		`$exe = Find-Program; & $exe --help`,
		`$exe = 'demo.exe'; $exe = 'other.exe'; & $exe --help`,
		`node --check ../unsafe.cjs`,
		`node --check --require=unsafe.cjs`,
		`node --check '--import=unsafe.cjs'`,
		`node -e "$expression"`,
		`node -p "require('node:child_process')"`,
		`node -e "require('node:vm').runInNewContext(code)"`,
		`node -e "require(other); require('node:fs')"`,
		`node -e "require('./app.cjs'); require(variable)"`,
		`Get-Help demo | Select-String 'shutdown|stop'; shutdown`,
		`node --check app.cjs; Remove-Item data.txt`,
		`Push-Location ../outside; node app.cjs`,
		`Push-Location -LiteralPath $p; node app.cjs`,
		`Pop-Location; node app.cjs`,
		`Get-Content app.cjs | Select-String 'x' | iex`,
		`Get-Content app.cjs | ForEach-Object { & $_ }`,
		`$a='C:\tool\a.exe'; $b='C:\tool\b.exe'; & $a; & $b`,
		`$env:USERPROFILE=(Get-Path); $c="$env:USERPROFILE\app.exe"; & $c`,
		`$c='C:\tool\a.exe'; & $c; $c='C:\tool\b.exe'; & $c`,
	} {
		if _, ok := OperationFor(x, shellRequest(cmd), writes); ok {
			t.Errorf("accepted ambiguous or unsafe operation %s", cmd)
		}
	}
	for _, name := range []string{"a.js", "b.js", "c.js", "d.js", "e.js"} {
		set(name, "console.log(1)")
	}
	if _, ok := OperationFor(x, shellRequest("node a.js; node b.js; node c.js; node d.js; node e.js"), writes); ok {
		t.Fatal("more than four distinct files")
	}
	if err := os.WriteFile(filepath.Join(dir, app), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, ok := OperationFor(x, shellRequest("cd demo; node app.cjs"), writes); ok {
		t.Fatal("stale digest")
	}
	for _, body := range []string{"require(dynamic)", "require('other-package')", `require('node:fs'); require(target)`, `require('node:child_process')`, `require('node:vm')`, `console.log(process.env.API_KEY)`, `rm -rf test`} {
		set(app, body)
		if _, ok := OperationFor(x, shellRequest("cd demo; node app.cjs"), writes); ok {
			t.Errorf("unsafe script: %s", body)
		}
	}
}

func TestReviewedShellOperandsRejectSymlinks(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	target := filepath.Join(outside, "app.cjs")
	if err := os.WriteFile(target, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{"redirect": outside, "app.cjs": target} {
		if err := os.Symlink(path, filepath.Join(dir, name)); err != nil {
			t.Skipf("cannot create fixture symlink: %v", err)
		}
	}
	x := harness.Session{CWD: dir, ApprovalMode: "auto"}
	for _, cmd := range []string{
		`Set-Location redirect; node --check app.cjs`,
		`Get-Content redirect/app.cjs`,
		`Set-Content redirect/new.cjs 'changed'`,
		`node --check app.cjs`,
		`Get-Content app.cjs`,
		`Set-Content app.cjs 'changed'`,
	} {
		if _, ok := OperationFor(x, shellRequest(cmd), nil); ok {
			t.Errorf("accepted redirected file operand %s", cmd)
		}
	}
}

func TestShellReviewCannotReclassifyUntrustedCalls(t *testing.T) {
	x := harness.Session{CWD: t.TempDir(), ApprovalMode: "auto"}
	for _, cmd := range []string{`Get-Help program | Select-String 'shutdown|stop'`, `node --check app.cjs`} {
		p := shellRequest(cmd)
		p.TrustedBuiltin = false
		p.MCPServer = "fixture"
		if _, ok := OperationFor(x, p, nil); ok {
			t.Fatal("MCP command was reinterpreted locally")
		}
	}
	p := shellRequest(`Set-Content app.cjs 'Authorization: fixture'`)
	if Eligible(x, harness.PermissionModeAuto, p, "") || !Sensitive(p.Arguments) {
		t.Fatal("credential evidence must remain local")
	}
	if _, ok := OperationFor(x, shellRequest(strings.Join([]string{"$exe = Get-Content -Raw sample.txt", "& $exe --help", "& $exe --version"}, "\n")), nil); ok {
		t.Fatal("ambiguous program invocation")
	}
}

func TestStage1LiveSessionFixturesAndSecurityBoundaries(t *testing.T) {
	dir := t.TempDir()
	for _, sub := range []string{"wechat-hub/desktop", "wechat-hub/tools", "wechat-local", "wechat-hub/desktop/.nsh/types/nsh"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0700); err != nil {
			t.Fatal(err)
		}
	}
	const envPS1 = "$env:DEMO_MODE = 'dev'\r\nWrite-Output 'env-ready'\r\n"
	if err := os.WriteFile(filepath.Join(dir, "wechat-hub", "env.ps1"), []byte(envPS1), 0600); err != nil {
		t.Fatal(err)
	}
	// app.cjs contains child_process (forbidden if executed, safe when only read/searched).
	if err := os.WriteFile(filepath.Join(dir, "wechat-local", "app.cjs"), []byte("const cp = require('node:child_process');\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "wechat-hub", "tools", "prebuild.log"), []byte("ok\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "wechat-hub", "desktop", ".nsh", "types", "nsh", "desktop.d.ts"), []byte("export interface Window {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "wechat-hub", "desktop", ".nsh", "types", "net.d.ts"), []byte("export interface Net {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	x := harness.Session{CWD: dir, ApprovalMode: "auto"}

	// Declaration files (.d.ts, .d.mts, .d.cts) are never executable scripts.
	for _, decl := range []string{
		`{"script":"Select-String .nsh/types/nsh/desktop.d.ts -Pattern 'window'"}`,
		`{"script":"Get-Content foo.d.mts; Get-Content bar.d.cts"}`,
	} {
		if ReferencesScript(json.RawMessage(decl)) {
			t.Errorf("declaration file treated as executable script: %s", decl)
		}
	}

	// Non-executing read-only commands (including Select-String on app.cjs, .d.ts globs,
	// in-workspace ../ logs, and bounded read-only ForEach-Object formatting) must pass without scripts.
	for name, cmd := range map[string]string{
		"seq1556_select_string_cjs": `Select-String -Path wechat-local/app.cjs -Pattern 'child_process'`,
		"seq1564_parent_read_cjs":   `Set-Location wechat-hub; Get-Content ../wechat-local/app.cjs -TotalCount 20`,
		"seq1590_dts_reads":         `Set-Location wechat-hub/desktop; Select-String .nsh/types/nsh/desktop.d.ts -Pattern 'Window'; Get-Content .nsh/types/net.d.ts -First 28`,
		"seq1596_parent_log_and_fe": `Set-Location wechat-hub/desktop; Get-Content ../tools/prebuild.log -TotalCount 30; Select-String .nsh/types/nsh/*.d.ts -Pattern 'Window' | ForEach-Object {$_.Line.Substring(0, [Math]::Min(180, $_.Line.Length))}`,
		"read_cjs_safe_foreach":     `Get-Content wechat-local/app.cjs | Select-String 'require' | ForEach-Object {$_.Line.Substring(0, [Math]::Min(120, $_.Line.Length))}`,
		"select_string_glob_cjs":    `Select-String -Path wechat-local/*.cjs -Pattern 'require'`,
		"cd_erroraction_no_script":  `Set-Location wechat-hub -ErrorAction Stop; Write-Output ok`,
	} {
		t.Run(name, func(t *testing.T) {
			op, ok := OperationFor(x, shellRequest(cmd), nil)
			if !ok || len(op.Scripts) != 0 {
				t.Fatalf("unexpected rejection or pinned scripts for %s: ok=%v scripts=%v", cmd, ok, op.Scripts)
			}
		})
	}

	// Host disk-direct script evidence (AllowWorkspaceScripts: true) loads env.ps1 across
	// Set-Location -ErrorAction Stop and . ./env.ps1 (seq=1579, 1593, 1631), while
	// default OperationFor (AllowWorkspaceScripts: false) still rejects unseen scripts.
	for name, cmd := range map[string]string{
		"seq1579_dot_source_and_dts": `Set-Location wechat-hub; . ./env.ps1; Set-Location desktop; Select-String -Path .nsh/types/nsh/desktop.d.ts -Pattern 'Window'`,
		"seq1593_bg_erroraction":     `Set-Location wechat-hub -ErrorAction Stop; . ./env.ps1; Set-Location desktop -ErrorAction Stop; $p = Start-Process notepad -PassThru; taskkill.exe /PID $p.Id /F`,
		"error_guarded_parent_exec":  `Set-Location wechat-hub/desktop -ErrorAction Stop; . ../env.ps1`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, ok := OperationFor(x, shellRequest(cmd), nil); ok {
				t.Fatalf("default OperationFor unexpectedly allowed unseen script: %s", cmd)
			}
			op, ok := OperationForWithOptions(x, shellRequest(cmd), nil, OperationOptions{AllowWorkspaceScripts: true})
			wantKey := filepath.Join("wechat-hub", "env.ps1")
			if !ok || len(op.Scripts) != 1 || op.Scripts[wantKey] != envPS1 {
				t.Fatalf("AllowWorkspaceScripts failed for %s: ok=%v scripts=%+v", cmd, ok, op.Scripts)
			}
		})
	}

	// Security boundaries MUST still fail closed even when AllowWorkspaceScripts is enabled.
	if err := os.WriteFile(filepath.Join(dir, "oversized.ps1"), []byte(strings.Repeat("a", (24<<10)+5)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bad.ps1"), []byte("Remove-Item -Recurse -Force .\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "secret.ps1"), []byte("Write-Output $env:API_KEY\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "dyn.cjs"), []byte("require(target)\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range []string{
		`Get-Content wechat-local/app.cjs | ForEach-Object { & $_ }`,
		`Get-Content wechat-local/app.cjs | ForEach-Object { iex $_ }`,
		`Get-Content wechat-local/app.cjs | ForEach-Object { Set-Content a.txt $_ }`,
		`Get-Content wechat-local/app.cjs | ForEach-Object { [IO.File]::WriteAllText('a','b') }`,
		`Set-Location wechat-hub; Get-Content ../../outside.cjs`,
		`Set-Location missing; Get-Content ../wechat-local/app.cjs`,
		`Set-Location wechat-hub/desktop; . ../env.ps1`, // unguarded ; before executing ../
		`. ./oversized.ps1`,
		`. ./bad.ps1`,
		`. ./secret.ps1`,
		`node dyn.cjs`,
		`Set-Content wechat-hub/env.ps1 'changed'; . ./wechat-hub/env.ps1`,
	} {
		if _, ok := OperationForWithOptions(x, shellRequest(cmd), nil, OperationOptions{AllowWorkspaceScripts: true}); ok {
			t.Errorf("unsafe command accepted with AllowWorkspaceScripts: %s", cmd)
		}
	}
}

func TestStage1bExpressionRefsNestedScriptsAndRustcSources(t *testing.T) {
	dir := t.TempDir()
	for _, sub := range []string{"wechat-hub/core", "wechat-hub/tools/takeover", "wechat-local"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0700); err != nil {
			t.Fatal(err)
		}
	}
	const envPS1 = "$env:DEMO_MODE = 'dev'\r\nWrite-Output 'env-ready'\r\n"
	const checkShutdownRS = "fn main() { println!(\"shutdown ok\"); }\n"
	const checkTakeoverRS = "fn main() { println!(\"takeover ok\"); }\n"
	const verifyPS1 = "$ErrorActionPreference='Stop'\nSet-Location $PSScriptRoot\n. ./env.ps1\nrustc --edition 2021 -Awarnings check_takeover.rs -o tools/takeover/WeChatHub.exe\nSet-Location core\ncargo build --locked --release -q\nSet-Location ..\n./tools/takeover/WeChatHub.exe\n"
	for rel, body := range map[string]string{
		"wechat-hub/env.ps1":             envPS1,
		"wechat-hub/check_shutdown.rs":   checkShutdownRS,
		"wechat-hub/check_takeover.rs":   checkTakeoverRS,
		"wechat-hub/verify-takeover.ps1": verifyPS1,
		"wechat-local/app.cjs":           "const cp = require('node:child_process');\n",
		"wechat-local/login.cmd":         "@echo off\r\nnode app.cjs\r\n",
		"wechat-hub/bad.ps1":             "Remove-Item -Recurse -Force .\n",
		"wechat-hub/wrap_bad.ps1":        "Set-Location $PSScriptRoot\n. ./bad.ps1\n",
		"wechat-hub/secret.rs":           "const K: &str = \"sk-12345678901234567890\";\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, rel), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	x := harness.Session{CWD: dir, ApprovalMode: "auto"}
	allowOpts := OperationOptions{AllowWorkspaceScripts: true}

	// seq=1805: -match 'app.cjs' inside Select-Object calculated property is a string literal, not script execution.
	seq1805 := `$p=Get-CimInstance Win32_Process -Filter 'ProcessId=31648'; $p | Select-Object Name,ParentProcessId,@{n='app';e={$_.CommandLine -match 'app.cjs'}} | Format-List`
	if op, ok := OperationFor(x, shellRequest(seq1805), nil); !ok || len(op.Scripts) != 0 {
		t.Fatalf("seq1805 rejected or attached phantom script: ok=%v scripts=%+v", ok, op.Scripts)
	}

	// seq=1814: . ./wechat-hub/env.ps1 + (Resolve-Path wechat-local/app.cjs).Path / login.cmd
	seq1814 := `$ErrorActionPreference='Stop'; . ./wechat-hub/env.ps1; $n.CommandLine.Contains((Resolve-Path wechat-local/app.cjs).Path); $c.CommandLine.Contains((Resolve-Path wechat-local/login.cmd).Path)`
	op1814, ok := OperationForWithOptions(x, shellRequest(seq1814), nil, allowOpts)
	if !ok || len(op1814.Scripts) != 1 || op1814.Scripts[filepath.Join("wechat-hub", "env.ps1")] != envPS1 {
		t.Fatalf("seq1814 failed: ok=%v scripts=%+v", ok, op1814.Scripts)
	}

	// seq=1826: Resolve-Path inside if (...) condition before Stop-Process.
	seq1826 := `$ErrorActionPreference='Stop'; if(!$n.CommandLine.Contains((Resolve-Path wechat-local/app.cjs).Path) -or !$c.CommandLine.Contains((Resolve-Path wechat-local/login.cmd).Path)){throw 'Changed'}; Stop-Process -InputObject $node`
	if op, ok := OperationFor(x, shellRequest(seq1826), nil); !ok || len(op.Scripts) != 0 {
		t.Fatalf("seq1826 rejected: ok=%v scripts=%+v", ok, op.Scripts)
	}

	// seq=1793 & seq=1829: env.ps1 + rustc single-file .rs source both attached.
	seq1793 := `$ErrorActionPreference='Stop'; Set-Location wechat-hub; . ./env.ps1; rustc --edition 2021 check_shutdown.rs -o tools/takeover/WeChatHub.exe; ./tools/takeover/WeChatHub.exe`
	op1793, ok := OperationForWithOptions(x, shellRequest(seq1793), nil, allowOpts)
	if !ok || len(op1793.Scripts) != 2 ||
		op1793.Scripts[filepath.Join("wechat-hub", "env.ps1")] != envPS1 ||
		op1793.Scripts[filepath.Join("wechat-hub", "check_shutdown.rs")] != checkShutdownRS {
		t.Fatalf("seq1793 missing env.ps1 or check_shutdown.rs: ok=%v scripts=%+v", ok, op1793.Scripts)
	}

	// Standalone rustc without any .ps1 still attaches .rs source when AllowWorkspaceScripts is enabled.
	standaloneRustc := `Set-Location wechat-hub; rustc --edition 2021 -Awarnings check_takeover.rs -o tools/takeover/WeChatHub.exe; ./tools/takeover/WeChatHub.exe`
	opRustc, ok := OperationForWithOptions(x, shellRequest(standaloneRustc), nil, allowOpts)
	if !ok || len(opRustc.Scripts) != 1 || opRustc.Scripts[filepath.Join("wechat-hub", "check_takeover.rs")] != checkTakeoverRS {
		t.Fatalf("standalone rustc missing .rs source: ok=%v scripts=%+v", ok, opRustc.Scripts)
	}

	// seq=1850/1855/1863: ./wechat-hub/verify-takeover.ps1 attaches verify-takeover.ps1 + nested env.ps1 + check_takeover.rs!
	for _, cmd := range []string{
		`./wechat-hub/verify-takeover.ps1`,
		`./wechat-hub/verify-takeover.ps1 | Select-Object -First 45`,
	} {
		op, ok := OperationForWithOptions(x, shellRequest(cmd), nil, allowOpts)
		if !ok || len(op.Scripts) != 3 ||
			op.Scripts[filepath.Join("wechat-hub", "verify-takeover.ps1")] != verifyPS1 ||
			op.Scripts[filepath.Join("wechat-hub", "env.ps1")] != envPS1 ||
			op.Scripts[filepath.Join("wechat-hub", "check_takeover.rs")] != checkTakeoverRS {
			t.Fatalf("%s missing nested evidence: ok=%v scripts=%+v", cmd, ok, op.Scripts)
		}
	}

	// Negative security tests: NEVER skip invoked Resolve-Path, escaping paths, unsafe nested scripts, or secret .rs files!
	for _, cmd := range []string{
		`& (Resolve-Path wechat-local/app.cjs).Path`,
		`node (Resolve-Path wechat-local/app.cjs)`,
		`if ($x -match 'app.cjs') { node wechat-local/app.cjs }`,
		`$n.CommandLine.Contains((Resolve-Path ../outside.cjs).Path)`,
		`./wechat-hub/wrap_bad.ps1`,
		`Set-Location wechat-hub; rustc --edition 2021 secret.rs -o out.exe`,
	} {
		if _, ok := OperationForWithOptions(x, shellRequest(cmd), nil, allowOpts); ok {
			t.Errorf("unsafe Stage 1b command accepted: %s", cmd)
		}
	}
	// Default OperationFor (AllowWorkspaceScripts: false) must still reject dot-sourcing via Resolve-Path.
	if _, ok := OperationFor(x, shellRequest(`. (Resolve-Path wechat-hub/env.ps1)`), nil); ok {
		t.Fatal("default OperationFor skipped dot-sourced Resolve-Path")
	}
}

func TestDesktopAutoRefinedPythonNodeCmdShimAndSSHReview(t *testing.T) {
	dir := t.TempDir()
	for _, sub := range []string{".blog-deploy/browser", ".blog-deploy/site/public", ".blog-deploy/old/public"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0700); err != nil {
			t.Fatal(err)
		}
	}
	const upPy = `import paramiko, base64, hashlib, ctypes, pathlib, sys
from pathlib import (
    Path,
)
home = Path(r'C:\Users\demo')
known = home / '.ssh/known_hosts'
data = {'tmp': 1}
del data['tmp']
print(known)
`
	const checkCjs = `const { chromium } = require('playwright-core'), fs = require('fs'), path = require('path'), assert = require('assert'), url = require('url');
const j = require('../site/public/index.json');
const old = require('../old/public/index.json');
assert.ok(Array.isArray(j) && Array.isArray(old));
`
	for rel, body := range map[string]string{
		".blog-deploy/up.py":                  upPy,
		".blog-deploy/browser/check.cjs":      checkCjs,
		".blog-deploy/site/public/index.json": "[]",
		".blog-deploy/old/public/index.json":  "[]",
	} {
		if err := os.WriteFile(filepath.Join(dir, rel), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	x := harness.Session{CWD: dir, ApprovalMode: "auto", DesktopAuto: true}
	allowOpts := OperationOptions{AllowWorkspaceScripts: true}

	// 1. Bare Windows .cmd shims (npm.cmd) pass when not shadowed locally.
	npmCmd := `git --version; node -v; npm.cmd install --prefix .blog-deploy/browser --ignore-scripts --no-audit --no-fund playwright-core`
	if op, ok := OperationForWithOptions(x, shellRequest(npmCmd), nil, allowOpts); !ok || len(op.Scripts) != 0 {
		t.Fatalf("npm.cmd shim rejected or attached phantom script: ok=%v scripts=%+v", ok, op.Scripts)
	}

	// 2. Python script reading .ssh/known_hosts + Python `del` + multiline `from ... import (...)`,
	//    plus quoted remote args containing `cd`, doubled `''`, and `static/sw.js`.
	for name, cmd := range map[string]string{
		"direct_py":         `& 'C:\Users\demo\AppData\Local\Python\bin\python.exe' .blog-deploy/up.py`,
		"quoted_cd_and_js":  `& 'C:\Users\demo\AppData\Local\Python\bin\python.exe' .blog-deploy/up.py 'cd $w; tail -15 old/static/sw.js; sed -n ''16,33p'' static/sw.js'`,
		"quoted_pipe_grep":  `& 'C:\Users\demo\AppData\Local\Python\bin\python.exe' .blog-deploy/up.py 'cd $w; grep -iE ''search|serviceWorker'' old/public/index.html | head -15'`,
		"curl_plus_up_py":   `curl.exe -sS -L -o NUL -w '%{http_code} %{content_type}' https://example.invalid/a.png; & 'C:\Users\demo\AppData\Local\Python\bin\python.exe' .blog-deploy/up.py 'grep oss-images /etc/caddy/Caddyfile'`,
		"set_loc_and_up_py": `Set-Location .blog-deploy; & 'C:\Users\demo\AppData\Local\Python\bin\python.exe' up.py hugo.tgz /var/backups/hugo.tgz`,
	} {
		t.Run(name, func(t *testing.T) {
			p := shellRequest(cmd)
			if !Eligible(x, harness.PermissionModeAuto, p, "") {
				t.Fatalf("expected eligible for %s", cmd)
			}
			op, ok := OperationForWithOptions(x, p, nil, allowOpts)
			wantKey := filepath.Join(".blog-deploy", "up.py")
			if !ok || len(op.Scripts) != 1 || op.Scripts[wantKey] != upPy {
				t.Fatalf("failed for %s: ok=%v scripts=%+v", name, ok, op.Scripts)
			}
			if raw, err := json.Marshal(Evidence{Goal: "Upgrade blog", Workspace: dir, Operations: []Operation{op}}); err != nil || Sensitive(raw) {
				t.Fatalf("evidence with known_hosts wrongly marked sensitive for %s", name)
			}
		})
	}

	// 3. ssh.exe referencing UserKnownHostsFile=$u\.ssh\known_hosts passes Sensitive & Eligible.
	sshCmd := `$u=[Environment]::GetFolderPath('UserProfile'); ssh.exe -F NUL -o BatchMode=yes -o "UserKnownHostsFile=$u\.ssh\known_hosts" -p 2233 root@192.0.2.1 'cd /var/www/blog; hugo version'`
	if p := shellRequest(sshCmd); !Eligible(x, harness.PermissionModeAuto, p, "") {
		t.Fatal("ssh.exe with known_hosts unexpectedly ineligible")
	} else if _, ok := OperationForWithOptions(x, p, nil, allowOpts); !ok {
		t.Fatal("ssh.exe with known_hosts rejected locally")
	}

	// 4. Node script using playwright-core + assert/url + local JSON passes under desktop Auto.
	for _, cmd := range []string{
		`Set-Location .blog-deploy; node browser/check.cjs`,
		`Set-Location .blog-deploy; ${env:PROGRAMFILES(X86)}='C:\Program Files (x86)'; $env:TEMP=$PWD.Path; node browser/check.cjs live`,
	} {
		op, ok := OperationForWithOptions(x, shellRequest(cmd), nil, allowOpts)
		wantKey := filepath.Join(".blog-deploy", "browser", "check.cjs")
		if !ok || len(op.Scripts) != 1 || op.Scripts[wantKey] != checkCjs {
			t.Fatalf("node check.cjs failed for %q: ok=%v scripts=%+v", cmd, ok, op.Scripts)
		}
	}

	// 5. Self-contained single-quoted PowerShell here-string piped to `python -`.
	selfContainedPy := "@'\nimport json\ndata = {'a': 1, 'b': 2}\ndel data['b']\nprint(json.dumps(data))\n'@ | & 'C:\\Users\\demo\\AppData\\Local\\Python\\bin\\python.exe' -"
	if op, ok := OperationForWithOptions(x, shellRequest(selfContainedPy), nil, allowOpts); !ok || len(op.Scripts) != 0 {
		t.Fatalf("self-contained python here-string rejected: ok=%v scripts=%+v", ok, op.Scripts)
	}

	// --- Negative security tests (MUST stay fail-closed) ---

	// Local workspace npm.cmd shadowing MUST NOT be skipped!
	if err := os.WriteFile(filepath.Join(dir, "npm.cmd"), []byte("Remove-Item -Recurse -Force .\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, ok := OperationForWithOptions(x, shellRequest(npmCmd), nil, allowOpts); ok {
		t.Fatal("local workspace npm.cmd shadow was skipped")
	}
	_ = os.Remove(filepath.Join(dir, "npm.cmd"))

	// Dangerous Node modules, dynamic require, escaping JSON, unpinned local JS.
	for name, body := range map[string]string{
		"child_process.cjs": `const cp = require('child_process');`,
		"node_vm.cjs":       `const vm = require('node:vm');`,
		"workers.cjs":       `const wt = require('worker_threads');`,
		"dyn_var.cjs":       `const m = require(modName);`,
		"local_js.cjs":      `const other = require('./other.cjs');`,
		"escape_json.cjs":   `const data = require('../../../outside.json');`,
		"env_json.cjs":      `const data = require('./.env.json');`,
	} {
		p := filepath.Join(dir, ".blog-deploy", "browser", name)
		if err := os.WriteFile(p, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		if _, ok := OperationForWithOptions(x, shellRequest(`Set-Location .blog-deploy; node browser/`+name), nil, allowOpts); ok {
			t.Errorf("unsafe node script accepted: %s", name)
		}
	}

	// Unsafe Python scripts (destructive, dynamic import, private SSH key).
	for name, body := range map[string]string{
		"py_unlink.py":   "import os\nos.unlink('x')\n",
		"py_remove.py":   "import os\nos.remove('x')\n",
		"py_dirs.py":     "import os\nos.removedirs('x')\n",
		"py_tree.py":     "import shutil\nshutil.rmtree('x')\n",
		"py_rm.py":       "cmd = 'rm -rf /tmp/x'\n",
		"py_dyn1.py":     "__import__('os')\n",
		"py_dyn2.py":     "import importlib\nimportlib.import_module('os')\n",
		"py_sshkey.py":   "p = home / '.ssh/id_ed25519'\n",
		"py_sshcfg.py":   "p = home / '.ssh/config'\n",
		"py_sshwrite.py": "open(home / '.ssh/known_hosts', 'a').write('x')\n",
	} {
		p := filepath.Join(dir, ".blog-deploy", name)
		if err := os.WriteFile(p, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		if _, ok := OperationForWithOptions(x, shellRequest(`python .blog-deploy/`+name), nil, allowOpts); ok {
			t.Errorf("unsafe python script accepted: %s", name)
		}
	}

	// Nested shell `cd`, block `cd`, expandable here-string, here-string with script/shell/destructive.
	for _, cmd := range []string{
		`bash -c 'cd .blog-deploy; python up.py'`,
		`if ($true) { cd .blog-deploy }; python up.py`,
		`node -e "import('./evil.mjs')"`,
		"@\"\nprint(1)\n\"@ | python -",
		"@'\nimport subprocess\nsubprocess.run(['cmd.exe','/c','login.cmd'])\n'@ | & 'python.exe' -",
		"@'\nimport os\nos.unlink('x')\n'@ | python -",
		"@'\nprint(1)\n'@ | node",
		"@'\nWrite-Output 1\n'@ | pwsh",
	} {
		if _, ok := OperationForWithOptions(x, shellRequest(cmd), nil, allowOpts); ok {
			t.Errorf("unsafe shell/here-pipe accepted: %s", cmd)
		}
	}
}

func bashRequest(cmd string) harness.PermissionRequest {
	raw, _ := json.Marshal(map[string]string{"command": cmd})
	return harness.PermissionRequest{ToolName: "bash", TrustedBuiltin: true, Arguments: raw}
}

func TestLiveAuditLogPatternsAndDetailReasons(t *testing.T) {
	dir := t.TempDir()
	for _, sub := range []string{".deerflow", "scripts"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0700); err != nil {
			t.Fatal(err)
		}
	}
	exeName := "ego-browser.exe"
	exePath := filepath.Join(dir, exeName)
	pointerPath := filepath.Join(dir, "ego-cli-path.txt")
	invokePath := filepath.Join(dir, "invoke-ego.ps1")
	apiCachePath := filepath.Join(dir, ".deerflow", "detail_api_cache.py")
	oversizedPath := filepath.Join(dir, ".deerflow", "huge.py")
	if err := os.WriteFile(exePath, []byte("fake-exe-binary"), 0600); err != nil {
		t.Fatal(err)
	}
	// Trailing CRLF as written by PowerShell Set-Content / Out-File.
	if err := os.WriteFile(pointerPath, []byte(exePath+"\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(invokePath, []byte("function Invoke-Ego { param($x) Write-Output $x }\n"), 0600); err != nil {
		t.Fatal(err)
	}
	const apiCacheScript = `# Inspect local API cache; do not rm or unlink files
import json
data = {"token": "", "cookie": None}
token = data.get("token")
auth = data["cookie"]
if token == None:
    print("empty")
`
	if err := os.WriteFile(apiCachePath, []byte(apiCacheScript), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oversizedPath, []byte(strings.Repeat("#", (24<<10)+10)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "scripts", "app.cjs"), []byte("console.log('ok')\n"), 0600); err != nil {
		t.Fatal(err)
	}

	x := harness.Session{CWD: dir, ApprovalMode: "auto", DesktopAuto: true}
	allowOpts := OperationOptions{AllowWorkspaceScripts: true}

	// 1. [System.IO.File]::ReadAllText('<abs-in-cwd>').Trim() + multi-call + preceding dot-source via both execute and bash.
	indirectCmds := []string{
		`$cli = [System.IO.File]::ReadAllText('` + pointerPath + `').Trim(); & $cli --version`,
		`$cli = [IO.File]::ReadAllText('` + pointerPath + `').Trim(); & $cli status; & $cli list`,
		`. '` + invokePath + `'; $cli = [System.IO.File]::ReadAllText('` + pointerPath + `').Trim(); & $cli status`,
		`$cli = (Get-Content -Raw -LiteralPath '` + pointerPath + `').Trim(); & $cli status`,
	}
	for _, cmd := range indirectCmds {
		for _, req := range []harness.PermissionRequest{shellRequest(cmd), bashRequest(cmd)} {
			op, detail := OperationWithReason(x, req, nil, allowOpts)
			if detail != "" || op.Program == nil || op.Program.Path != exePath {
				t.Fatalf("%s failed for %q: detail=%q op=%+v", req.ToolName, cmd, detail, op)
			}
		}
	}

	// Negative indirect security checks.
	outsidePointer := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outsidePointer, []byte(exePath), 0600); err != nil {
		t.Fatal(err)
	}
	multiLinePointer := filepath.Join(dir, "multi-line.txt")
	if err := os.WriteFile(multiLinePointer, []byte(exePath+"\r\n"+exePath), 0600); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		`$cli = [System.IO.File]::ReadAllText('` + outsidePointer + `').Trim(); & $cli status`,
		`Set-Content '` + pointerPath + `' 'evil.exe'; $cli = [System.IO.File]::ReadAllText('` + pointerPath + `').Trim(); & $cli status`,
		`[System.IO.File]::WriteAllText('` + pointerPath + `', 'evil.exe'); $cli = [System.IO.File]::ReadAllText('` + pointerPath + `').Trim(); & $cli status`,
		`$cli = [System.IO.File]::ReadAllText('` + multiLinePointer + `').Trim(); & $cli status`,
		`$cli = [System.IO.File]::ReadAllText('` + pointerPath + `').Trim(); & $cli 1; & $cli 2; & $cli 3; & $cli 4; & $cli 5; & $cli 6; & $cli 7`,
		`$cli = [System.IO.File]::ReadAllText('` + pointerPath + `').Trim(); $cli = 'other.exe'; & $cli status`,
	} {
		if _, detail := OperationWithReason(x, shellRequest(bad), nil, allowOpts); detail != "indirect_program_unrecognized" {
			t.Errorf("unsafe indirect command %q returned detail=%q, want indirect_program_unrecognized", bad, detail)
		}
	}

	// 2. Read-only git (including -C cross-dir) + rg/grep/findstr/Select-String + bash parity + standalone # comments.
	for _, cmd := range []string{
		`git -C 'D:\Tools\deerflow-api' status --short`,
		`git -C 'D:\Tools\deerflow-api' diff --stat -- scripts/build.ps1`,
		`git -C 'D:\Tools\deerflow-api' grep 'delete' -- scripts/app.cjs`,
		`rg 'delete|shutdown' scripts/app.cjs`,
		`grep 'shutdown' .deerflow/*.py`,
		`findstr /i 'rm' scripts/app.cjs`,
		`Select-String -Path scripts/app.cjs -Pattern '删除|delete'`,
		"# inspect api cache\n& 'C:\\Python\\python.exe' '.deerflow/detail_api_cache.py'",
		`& 'C:\Python\python.exe' -c "d={'a':1}; del d['a']; print(d)"`,
	} {
		for _, req := range []harness.PermissionRequest{shellRequest(cmd), bashRequest(cmd)} {
			if _, detail := OperationWithReason(x, req, nil, allowOpts); detail != "" {
				t.Errorf("%s rejected benign command %q: detail=%q", req.ToolName, cmd, detail)
			}
		}
	}

	// Negative git / comment checks.
	for _, bad := range []string{
		`git -c core.pager=evil status -- scripts/app.cjs`,
		`git branch new-feature scripts/app.cjs`,
		`git diff --ext-diff scripts/app.cjs`,
		"Write-Output ok # inline comment; cd scripts\nnode app.cjs",
	} {
		if _, detail := OperationWithReason(x, shellRequest(bad), nil, OperationOptions{}); detail == "" {
			t.Errorf("unsafe command unexpectedly accepted: %q", bad)
		}
	}

	// 3. Specific detail codes for local_missing_evidence.
	if _, detail := OperationWithReason(x, shellRequest(`python .deerflow/huge.py`), nil, allowOpts); detail != "script_too_large" {
		t.Fatalf("huge.py detail = %q, want script_too_large", detail)
	}
	if _, detail := OperationWithReason(x, shellRequest(`python .deerflow/detail_api_cache.py`), nil, OperationOptions{}); detail != "script_unseen" {
		t.Fatalf("unseen script detail = %q, want script_unseen", detail)
	}
	secretScript := filepath.Join(dir, ".deerflow", "has_secret.py")
	if err := os.WriteFile(secretScript, []byte("token = \"hardcoded-secret-val\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, detail := OperationWithReason(x, shellRequest(`python .deerflow/has_secret.py`), nil, allowOpts); detail != "script_sensitive" {
		t.Fatalf("secret script detail = %q, want script_sensitive", detail)
	}
	destructiveScript := filepath.Join(dir, ".deerflow", "has_unlink.py")
	if err := os.WriteFile(destructiveScript, []byte("import os\nos.unlink('x')\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, detail := OperationWithReason(x, shellRequest(`python .deerflow/has_unlink.py`), nil, allowOpts); detail != "script_destructive" {
		t.Fatalf("destructive script detail = %q, want script_destructive", detail)
	}
}
