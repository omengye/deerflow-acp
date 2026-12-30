package runtime

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	pr "github.com/omengye/deerflow-acp/go-harness/internal/permissionreview"
	"github.com/omengye/deerflow-acp/go-harness/internal/session"
)

// Windows can create junctions without the developer-mode privilege needed
// for symlinks. Lstat does not mark them with ModeSymlink on Go 1.23+.
func TestTeamWorkspaceRejectsJunctionTargets(t *testing.T) {
	root, target := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(target, "run.ps1"), []byte("Write-Output 1"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "linked")
	cmd := exec.CommandContext(t.Context(), "powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
		"$ErrorActionPreference='Stop'; New-Item -Path $env:DEERFLOW_TEST_LINK -ItemType Junction -Target $env:DEERFLOW_TEST_TARGET | Out-Null")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	cmd.Env = append(os.Environ(), "DEERFLOW_TEST_LINK="+link, "DEERFLOW_TEST_TARGET="+target)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("directory junction unavailable: %v %s", err, out)
	}
	canonical, err := session.NormalizeWorkspace(target)
	if err != nil {
		t.Fatal(err)
	}
	if actual, err := session.NormalizeWorkspace(link); err != nil || !session.SameWorkspace(actual, canonical) {
		t.Fatal("workspace did not resolve to the actual directory", actual, err)
	}
	x := harness.Session{CWD: root}
	x.Team = &harness.TeamBinding{Seat: "worker", WriteDirectories: []string{"."}}
	req := harness.PermissionRequest{ToolName: "write_file", TrustedBuiltin: true, Arguments: json.RawMessage(`{"path":"linked/result.txt"}`)}
	if _, _, err := TeamTarget(x, req); !errors.Is(err, harness.ErrPermissionDenied) {
		t.Fatal("team write via junction", err)
	}
	if _, ok := pr.ReadWorkspaceScript(root, filepath.Join("linked", "run.ps1")); ok {
		t.Fatal("review read a script outside the workspace")
	}
}
