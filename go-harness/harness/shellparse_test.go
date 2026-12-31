package harness

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseShellBasicsAndOperators(t *testing.T) {
	prog := ParseShell(`$ErrorActionPreference='Stop'; Set-Location wechat-hub -ErrorAction Stop; $s = Get-Content -Raw app.cjs 2>&1 | Select-String -Pattern:'foo|bar'`)
	if prog.Uncertain {
		t.Fatalf("unexpected uncertain parse: %+v", prog)
	}
	if len(prog.Pipelines) != 3 {
		t.Fatalf("got %d pipelines, want 3", len(prog.Pipelines))
	}
	p0 := prog.Pipelines[0].Stages[0]
	if p0.AssignVar != "$ErrorActionPreference" || p0.AssignOp != "=" || p0.NameToken == nil || p0.NameToken.Value != "Stop" {
		t.Fatalf("unexpected assignment parse: %+v", p0)
	}
	kind, target, errStop, ok := ParseDirCommand(prog.Pipelines[1].Stages[0])
	if !ok || kind != "cd" || target != "wechat-hub" || !errStop {
		t.Fatalf("unexpected dir parse: kind=%q target=%q errStop=%v ok=%v", kind, target, errStop, ok)
	}
	p2 := prog.Pipelines[2]
	if len(p2.Stages) != 2 {
		t.Fatalf("got %d stages, want 2", len(p2.Stages))
	}
	if p2.Stages[0].AssignVar != "$s" || p2.Stages[0].Name != "get-content" || len(p2.Stages[0].Redirects) != 0 {
		t.Fatalf("unexpected stage 0: %+v", p2.Stages[0])
	}
	if p2.Stages[1].Name != "select-string" || len(p2.Stages[1].Args) != 1 || p2.Stages[1].Args[0].Raw != "-Pattern:'foo|bar'" {
		t.Fatalf("unexpected stage 1: %+v", p2.Stages[1])
	}
}

func TestParseShellTryFinallyUnwrapsPipelines(t *testing.T) {
	cmd := "Push-Location -LiteralPath 'demo'\ntry { node app.cjs 2>&1 | Select-Object -First 5 | Out-String } finally { Pop-Location }"
	prog := ParseShell(cmd)
	if prog.Uncertain {
		t.Fatalf("unexpected uncertain: %+v", prog)
	}
	if len(prog.Pipelines) != 3 {
		t.Fatalf("got %d pipelines, want 3: %+v", len(prog.Pipelines), prog.Pipelines)
	}
	kind, target, _, ok := ParseDirCommand(prog.Pipelines[0].Stages[0])
	if !ok || kind != "push" || target != "demo" {
		t.Fatalf("unexpected push: %q %q %v", kind, target, ok)
	}
	if len(prog.Pipelines[1].Stages) != 3 || prog.Pipelines[1].Stages[0].Name != "node" {
		t.Fatalf("unexpected try body: %+v", prog.Pipelines[1])
	}
	kind, _, _, ok = ParseDirCommand(prog.Pipelines[2].Stages[0])
	if !ok || kind != "pop" {
		t.Fatalf("unexpected finally pop: %q %v", kind, ok)
	}
}

func TestParseShellHereStringAndUncertainGuards(t *testing.T) {
	valid := "@'\n@echo off\nchcp 65001 >nul\n'@ | Set-Content login.cmd"
	prog := ParseShell(valid)
	if !prog.HasHereString || prog.Uncertain || len(prog.Pipelines) != 1 || len(prog.Pipelines[0].Stages) != 2 {
		t.Fatalf("unexpected here-string parse: %+v", prog)
	}
	if len(prog.Pipelines[0].Stages[0].Tokens) != 1 || prog.Pipelines[0].Stages[0].Tokens[0].Kind != ShellTokHereString {
		t.Fatalf("expected here-string token: %+v", prog.Pipelines[0].Stages[0])
	}

	indentedClose := "@'\nshutdown\n  '@ | Set-Content login.cmd"
	if p := ParseShell(indentedClose); !p.HasHereString || !p.Uncertain {
		t.Fatalf("indented closing marker must be uncertain: %+v", p)
	}

	for _, bad := range []string{
		"Write-Output hi # comment\ncd demo",
		"Write-Output `n hi",
		"Write-Output ‘quoted’",
		"echo hi\rWrite-Output ok",
		"Get-Content 'unclosed",
		"ForEach-Object { $_.Line",
		"echo hi >",
	} {
		if p := ParseShell(bad); !p.Uncertain {
			t.Errorf("expected uncertain for %q", bad)
		}
	}
	commented := ParseShell("Write-Output ok # comment; cd demo\nnode app.cjs")
	if len(commented.Pipelines) != 2 || !commented.Pipelines[1].AfterUncertainBoundary {
		t.Fatalf("comment must propagate AfterUncertainBoundary: %+v", commented.Pipelines)
	}

	standalone := ParseShell("# inspect workspace status\n  # second comment line\ngit status --short")
	if standalone.Uncertain || len(standalone.Pipelines) != 1 || standalone.Pipelines[0].AfterUncertainBoundary {
		t.Fatalf("standalone comment lines must not mark uncertain: %+v", standalone)
	}
	if req := ParseShell("#requires -Version 7.0\nWrite-Output ok"); !req.Uncertain {
		t.Fatalf("#requires directive must remain uncertain: %+v", req)
	}
}

func TestParseDirCommandFlagsAndRealDirUnder(t *testing.T) {
	for _, tc := range []struct {
		cmd       string
		kind      string
		target    string
		errorStop bool
		ok        bool
	}{
		{"Set-Location wechat-hub -ErrorAction Stop", "cd", "wechat-hub", true, true},
		{"Set-Location -ErrorAction Stop -LiteralPath 'wechat-hub/desktop'", "cd", "wechat-hub/desktop", true, true},
		{"Set-Location -EA:Stop wechat-hub", "cd", "wechat-hub", true, true},
		{"Push-Location -PassThru demo", "push", "demo", false, true},
		{"Pop-Location -ErrorAction Stop", "pop", "", true, true},
		{"Set-Location -Unknown demo", "cd", "", false, false},
		{"Set-Location $unknown", "cd", "", false, false},
		{"Set-Location file:demo", "cd", "", false, false},
		{"Pop-Location extra", "pop", "", false, false},
	} {
		prog := ParseShell(tc.cmd)
		kind, target, errStop, ok := ParseDirCommand(prog.Pipelines[0].Stages[0])
		if ok != tc.ok || kind != tc.kind || target != tc.target || errStop != tc.errorStop {
			t.Errorf("%q -> (%q,%q,%v,%v), want (%q,%q,%v,%v)", tc.cmd, kind, target, errStop, ok, tc.kind, tc.target, tc.errorStop, tc.ok)
		}
	}

	cwd := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cwd, "wechat-hub", "desktop"), 0700); err != nil {
		t.Fatal(err)
	}
	if !RealDirUnder(cwd, "wechat-hub/desktop") {
		t.Fatal("real nested dir rejected")
	}
	if RealDirUnder(cwd, "missing/desktop") || RealDirUnder(cwd, "../outside") {
		t.Fatal("missing or escaping dir accepted")
	}
	if !IsDeclarationFile("desktop.d.ts") || !IsDeclarationFile(".nsh/types/a.d.mts") || !IsDeclarationFile("x.D.CTS") || IsDeclarationFile("app.ts") {
		t.Fatal("declaration file detection failed")
	}
}

func TestParseShellDoubledSingleQuotes(t *testing.T) {
	cmd := `& 'C:\Python\python.exe' .blog-deploy/up.py '$w/hugo env | head -25; sed -n ''16,33p'' static/sw.js'`
	prog := ParseShell(cmd)
	if prog.Uncertain {
		t.Fatalf("unexpected uncertain parse for doubled single quotes: %+v", prog)
	}
	if len(prog.Pipelines) != 1 || len(prog.Pipelines[0].Stages) != 1 {
		t.Fatalf("doubled single quotes split pipeline: %+v", prog.Pipelines)
	}
	args := prog.Pipelines[0].Stages[0].Args
	if len(args) != 2 || args[1].Quote != '\'' || args[1].Value != "$w/hugo env | head -25; sed -n '16,33p' static/sw.js" {
		t.Fatalf("unexpected arg parse: %+v", args)
	}

	pipeInside := `& 'python.exe' up.py 'grep -iE ''search|serviceWorker'' index.html'`
	p2 := ParseShell(pipeInside)
	if p2.Uncertain || len(p2.Pipelines) != 1 || len(p2.Pipelines[0].Stages) != 1 {
		t.Fatalf("pipe inside doubled single quotes split stage: %+v", p2)
	}
	if got := p2.Pipelines[0].Stages[0].Args[1].Value; got != "grep -iE 'search|serviceWorker' index.html" {
		t.Fatalf("unexpected decoded value: %q", got)
	}

	empty := ParseShell(`echo '' ok`)
	if empty.Uncertain || len(empty.Pipelines[0].Stages[0].Args) != 2 || empty.Pipelines[0].Stages[0].Args[0].Value != "" {
		t.Fatalf("empty single quotes broken: %+v", empty)
	}

	literalQuote := ParseShell(`echo '''' ok`)
	if literalQuote.Uncertain || literalQuote.Pipelines[0].Stages[0].Args[0].Value != "'" {
		t.Fatalf("four single quotes broken: %+v", literalQuote)
	}

	unclosed := ParseShell(`echo '''`)
	if !unclosed.Uncertain {
		t.Fatalf("three single quotes must be uncertain: %+v", unclosed)
	}

	blockCmd := `ForEach-Object { $_ -replace ''a|b'', ''c'' }`
	blk := ParseShell(blockCmd)
	if blk.Uncertain || len(blk.Pipelines) != 1 || len(blk.Pipelines[0].Stages) != 1 {
		t.Fatalf("doubled single quotes inside block broke parse: %+v", blk)
	}
}
