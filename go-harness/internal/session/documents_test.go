package session

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/testutil"
)

func TestDocumentPathPinsParentAndRejectsRedirects(t *testing.T) {
	home := testutil.CanonicalTempDir(t)
	dir := filepath.Join(home, "external")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "报告 1.txt")
	root, name, err := OpenDocument(file)
	if err != nil {
		t.Fatal(err)
	}
	if name != filepath.Base(file) || root.Name() != dir {
		t.Fatalf("unexpected document scope %q %q", root.Name(), name)
	}
	if err = root.WriteFile(name, []byte("ok"), 0600); err != nil {
		t.Fatal(err)
	}
	root.Close()
	reject := func(path string) {
		t.Helper()
		r, _, err := OpenDocument(path)
		if err == nil {
			r.Close()
			t.Fatalf("opened %q", path)
		}
	}
	for _, p := range []string{dir, "", "../outside", "./file", "relative.txt", dir + "/../outside", dir + "/./file", file + ":stream", file + " ", file + ".", file + "/child", "//server/share/note.txt", dir + "/*.txt", file + "\x00"} {
		reject(p)
	}
	if runtime.GOOS == "windows" {
		// Directory junctions are available even without symlink privileges.
		link := filepath.Join(home, "junction")
		cmd := exec.CommandContext(t.Context(), "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", `$ErrorActionPreference='Stop'; New-Item -ItemType Junction -Path $env:TEST_DOC_LINK -Target $env:TEST_DOC_TARGET | Out-Null`)
		cmd.Env = append(os.Environ(), "TEST_DOC_LINK="+link, "TEST_DOC_TARGET="+dir)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("cannot create test junction: %v %s", err, out)
		}
		viaLink := filepath.Join(link, name)
		if data, err := os.ReadFile(viaLink); err != nil || string(data) != "ok" {
			t.Fatalf("invalid junction: %q %v", data, err)
		}
		reject(viaLink)
		reject(filepath.Join(link, "new.txt"))
	}
	t.Run("symlinks", func(t *testing.T) {
		for _, target := range []string{file, dir} {
			link := filepath.Join(home, "link-"+filepath.Base(target))
			if err := os.Symlink(target, link); err != nil {
				t.Skipf("symlinks not available here: %v", err)
			}
			reject(link)
			reject(filepath.Join(link, "file.txt"))
		}
	})
}

func TestDocumentNativeBash(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Windows desktop maps bash to PowerShell")
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("Bash not installed")
	}
	x := harness.Session{CWD: testutil.CanonicalTempDir(t), ApprovalMode: harness.ApprovalAuto}
	ctx := WithLocalDocuments(t.Context())
	dir := testutil.CanonicalTempDir(t)
	src, dst := filepath.Join(dir, "source.txt"), filepath.Join(dir, "output 1.txt")
	if err := os.WriteFile(src, []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
	cmd := "cat " + quote(src) + " > " + quote(dst)
	args, _ := json.Marshal(map[string]string{"command": cmd})
	p := harness.PermissionRequest{TrustedBuiltin: true, ToolName: "bash", Arguments: args}
	if refs := p.DocumentAccesses(); len(refs) != 2 || refs[0].Write || !refs[1].Write || harness.ToolRisk(p, x.CWD, "") != harness.RiskLow {
		t.Fatalf("unexpected access for %s: %#v", cmd, refs)
	}
	if err := CheckShellDocuments(ctx, x, p); err != nil {
		t.Fatal(err)
	}
	proc := exec.CommandContext(ctx, bash, "-c", cmd)
	proc.Dir = x.CWD
	if out, err := proc.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if got, err := os.ReadFile(dst); err != nil || string(got) != "outside" {
		t.Fatalf("%v: %q", err, got)
	}
}

func TestDocumentShellRespectsTeamScope(t *testing.T) {
	x := harness.Session{CWD: testutil.CanonicalTempDir(t), ApprovalMode: harness.ApprovalTeamTools}
	x.Team = &harness.TeamBinding{ExecutionKind: "work", BindingID: "b", ResourceIdentity: "node", ReadWorkspace: true, WriteDirectories: []string{"docs"}}
	path := filepath.Join(testutil.CanonicalTempDir(t), "other.txt")
	check := func(cmd string, allowed bool) {
		t.Helper()
		args, _ := json.Marshal(map[string]string{"command": cmd})
		err := CheckShellDocuments(t.Context(), x, harness.PermissionRequest{TrustedBuiltin: true, ToolName: "bash", Arguments: args})
		if allowed && err != nil || !allowed && !errors.Is(err, harness.ErrPermissionDenied) {
			t.Fatalf("command %q allowed=%t: %v", cmd, allowed, err)
		}
	}
	check("cat '"+path+"'", true)
	check("Get-Content -LiteralPath '"+path+"' | Select-String 'HTTP/|location:|content-type'", true)
	for _, cmd := range []string{"echo x > '" + path + "'", "bash -lc \"echo x >> '" + path + "'\"", "Set-Content -Path '" + path + "' -Value ok", "pwsh -NoProfile -Command \"Add-Content -LiteralPath '" + path + "' -Value test\""} {
		check(cmd, false)
	}
	x.Team.WriteDirectories = []string{"."}
	check("echo x > '"+path+"'", true)
	check("Get-Content '../note.txt'", false)
	check("echo hi > ../note.txt", false)
	x.Team.ReadWorkspace = false
	check("cat '"+path+"'", false)
	check("Select-String 'Duration|Stream #0:|frame=|Error' -LiteralPath '"+path+"'", false)
	check("Write-Output 'text' | Select-String 'Duration|Stream #0:|frame=|Error'", true)
	check("gc '"+path+"' | Set-Content '"+path+"'", false)
}

func TestCheckShellDocumentsAllowsInWorkspaceParentTraversal(t *testing.T) {
	cwd := testutil.CanonicalTempDir(t)
	if err := os.MkdirAll(filepath.Join(cwd, "wechat-hub", "desktop"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(cwd, "wechat-hub", "tools"), 0700); err != nil {
		t.Fatal(err)
	}
	x := harness.Session{CWD: cwd, ApprovalMode: harness.ApprovalAuto}
	ctx := WithLocalDocuments(t.Context())
	check := func(cmd string, allowed bool) {
		t.Helper()
		args, _ := json.Marshal(map[string]string{"script": cmd})
		err := CheckShellDocuments(ctx, x, harness.PermissionRequest{TrustedBuiltin: true, ToolName: "execute", Arguments: args})
		if allowed && err != nil {
			t.Fatalf("expected allowed for %q, got %v", cmd, err)
		}
		if !allowed && !errors.Is(err, harness.ErrPermissionDenied) {
			t.Fatalf("expected permission denied for %q, got %v", cmd, err)
		}
	}
	check(`Set-Location wechat-hub/desktop; Get-Content ../tools/prebuild.log -TotalCount 20`, true)
	check(`Set-Location wechat-hub -ErrorAction Stop; Get-Content ../tools/prebuild.log`, true)
	check(`Set-Location missing/desktop; Get-Content ../tools/prebuild.log`, false)
	check(`Set-Location wechat-hub; Get-Content ../../outside.log`, false)
	check(`Get-Content ../outside.log`, false)
}
