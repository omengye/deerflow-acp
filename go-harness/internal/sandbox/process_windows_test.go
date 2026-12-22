package sandbox

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"golang.org/x/sys/windows"
)

func hideTestProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
}
func processAlive(pid int) bool {
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	state, err := windows.WaitForSingleObject(h, 0)
	return err == nil && state == uint32(windows.WAIT_TIMEOUT)
}

func TestPowerShellPreservesSystemDrive(t *testing.T) {
	cwd := t.TempDir()
	drive := filepath.VolumeName(os.Getenv("SystemRoot"))
	if drive == "" {
		t.Fatal("missing Windows system volume")
	}
	t.Setenv("SystemDrive", drive)
	b := newTestBackend(t, harness.SandboxConfig{Enabled: true, Provider: harness.SandboxPowerShell, AllowShell: true}, cwd)
	cmd := harness.CommandRequest{Script: `Get-Date | Out-Null; [Console]::Write($env:SystemDrive)`}
	s := waitTask(t, b, launchTask(t, b, cmd).ID)
	if s.State != harness.CommandCompleted || s.Stdout.Text != drive {
		t.Fatalf("PowerShell state %s, SystemDrive %q, want %q", s.State, s.Stdout.Text, drive)
	}
	if _, err := os.Stat(filepath.Join(cwd, "%SystemDrive%")); !os.IsNotExist(err) {
		t.Fatalf("unexpected Windows cache path in workspace: %v", err)
	}
}

func TestWindowsJobResourceLimits(t *testing.T) {
	cfg := testConfig(t)
	cfg.Limits.MemoryBytes = 256 << 20
	cfg.Limits.MaxProcesses = 2
	cfg.Limits.CPUPercent = 50
	b := newTestBackend(t, cfg, t.TempDir())
	s := waitTask(t, b, launchTask(t, b, helperRequest(t, "echo")).ID)
	if !s.TerminationConfirmed || s.ExitCode == nil || *s.ExitCode != 7 {
		t.Fatalf("Job limits: %+v", s)
	}
	if _, err := b.Poll(context.Background(), s.ID); err != nil {
		t.Fatal(err)
	}
	if s.State != harness.CommandFailed {
		t.Fatal(s.State)
	}
}

// Windows App Execution Aliases can launch through a broker outside the
// command's Job. Opt in on hosts with Python Manager to exercise that path.
func TestWindowsPythonAliasCleanup(t *testing.T) {
	if os.Getenv("DEERFLOW_TEST_PYTHON_ALIAS") != "1" {
		t.Skip("set DEERFLOW_TEST_PYTHON_ALIAS=1 on a Python Manager host")
	}
	for _, mode := range []string{"cancel", "timeout", "parent_exit"} {
		t.Run(mode, func(t *testing.T) { testWindowsPythonAliasCleanup(t, mode) })
	}
}

func testWindowsPythonAliasCleanup(t *testing.T, mode string) {
	cwd := t.TempDir()
	fixture := "import os,pathlib,time\npathlib.Path('python.pid').write_text(str(os.getpid()))\nprint('ready',flush=True)\ntime.sleep(30)\n"
	if err := os.WriteFile(filepath.Join(cwd, "fixture.py"), []byte(fixture), 0600); err != nil {
		t.Fatal(err)
	}
	b := newTestBackend(t, harness.SandboxConfig{Enabled: true, Provider: harness.SandboxPowerShell, AllowShell: true, Environment: map[string]string{
		"LOCALAPPDATA": os.Getenv("LOCALAPPDATA"), "APPDATA": os.Getenv("APPDATA"), "USERPROFILE": os.Getenv("USERPROFILE"),
		"PYTHON_MANAGER_AUTOMATIC_INSTALL": "false",
	}, Limits: harness.CommandLimits{Timeout: 30 * time.Second}}, cwd)
	request := harness.CommandRequest{Script: "python fixture.py"}
	expected := harness.CommandCancelled
	if mode == "timeout" {
		request.Timeout = 5 * time.Second
		expected = harness.CommandTimedOut
	} else if mode == "parent_exit" {
		request.Script = `Start-Process -FilePath python -ArgumentList 'fixture.py' -NoNewWindow; while (-not (Test-Path -LiteralPath 'python.pid')) { Start-Sleep -Milliseconds 20 }; exit 0`
		expected = harness.CommandCompleted
	}
	s := launchTask(t, b, request)
	var pid int
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(filepath.Join(cwd, "python.pid"))
		if err == nil {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(data)))
			if pid > 0 {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if pid == 0 {
		t.Fatalf("Python alias did not start: %+v", waitTask(t, b, s.ID))
	}
	// Retain the exact process handle so a failing test never leaves the
	// sleeping fixture behind and cannot terminate a reused PID.
	handle, err := windows.OpenProcess(windows.PROCESS_TERMINATE|windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil && mode != "parent_exit" {
		t.Fatal(err)
	}
	if err == nil {
		defer windows.CloseHandle(handle)
		defer windows.TerminateProcess(handle, 1)
	}
	if mode == "cancel" {
		if err := b.Close(); err != nil {
			t.Fatal(err)
		}
	}
	s = waitTask(t, b, s.ID)
	if !s.TerminationConfirmed || s.State != expected {
		t.Fatalf("Python alias cancellation: %+v", s)
	}
	if processAlive(pid) {
		t.Fatal("Python alias descendant survived command cancellation")
	}
}

func TestWindowsDescendantLifetimeRejectsReusedParents(t *testing.T) {
	for _, tc := range []struct {
		child, parent, exited uint64
		want                  bool
	}{
		{90, 100, 0, false},
		{110, 100, 120, true},
		{121, 100, 120, false},
		{110, 100, 0, true},
	} {
		if got := withinParentLifetime(tc.child, tc.parent, tc.exited); got != tc.want {
			t.Errorf("lifetime %+v: got %v", tc, got)
		}
	}
}

func TestWindowsDescendantDiscoveryRejectsStaleParentBeforeOpen(t *testing.T) {
	parent := windows.CurrentProcess()
	created, _, err := processLifetime(parent)
	if err != nil {
		t.Fatal(err)
	}
	leader := windowsProcessIdentity{windows.GetCurrentProcessId(), created}
	tree := windowsTree{owned: []windowsOwnedProcess{{leader, parent}}}
	stale := windowsProcessIdentity{pid: leader.pid + 1, created: created - 1}
	children := map[uint32][]windowsProcessIdentity{leader.pid: {stale}}
	var opened []windowsProcessIdentity
	deny := func(id windowsProcessIdentity) (windows.Handle, error) {
		opened = append(opened, id)
		return 0, windows.ERROR_ACCESS_DENIED
	}
	if err := tree.trackDescendants(children, deny); err != nil || len(opened) != 0 {
		t.Fatalf("stale child of recycled parent PID: opened=%v err=%v", opened, err)
	}
	child := windowsProcessIdentity{pid: leader.pid + 2, created: created + 1}
	children[leader.pid] = append(children[leader.pid], child)
	if err := tree.trackDescendants(children, deny); !errors.Is(err, windows.ERROR_ACCESS_DENIED) || !slices.Equal(opened, []windowsProcessIdentity{child}) {
		t.Fatalf("unconfirmed child: opened=%v err=%v", opened, err)
	}
}

func TestWindowsProcessSnapshotMatchesHandleIdentity(t *testing.T) {
	children, err := windowsProcessChildren()
	if err != nil {
		t.Fatal(err)
	}
	created, _, err := processLifetime(windows.CurrentProcess())
	if err != nil {
		t.Fatal(err)
	}
	self := windowsProcessIdentity{windows.GetCurrentProcessId(), created}
	if !slices.Contains(children[uint32(os.Getppid())], self) {
		t.Fatal("snapshot did not identify the running test process")
	}
	self.created-- // The current PID no longer identifies this snapshot entry.
	handle, err := self.openForCleanup()
	if handle != 0 {
		windows.CloseHandle(handle)
	}
	if err != nil || handle != 0 {
		t.Fatalf("reused PID returned handle %v, err=%v", handle, err)
	}
}

func TestWindowsObservationHandleRequiresConfirmedExit(t *testing.T) {
	request := helperRequest(t, "sleep")
	cmd := exec.Command(request.Executable, request.Args...)
	cmd.Env = append(os.Environ(), "DEERFLOW_SANDBOX_HELPER=1")
	hideTestProcess(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	pid := uint32(cmd.Process.Pid)
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, pid)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(handle)
	created, _, err := processLifetime(handle)
	if err != nil {
		t.Fatal(err)
	}
	tree := windowsTree{owned: []windowsOwnedProcess{{windowsProcessIdentity{pid, created}, handle}}}
	if err := tree.terminateDescendants(time.Now().Add(50 * time.Millisecond)); err == nil {
		t.Fatal("confirmed exit of a live process with an observation-only handle")
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := tree.terminateDescendants(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("could not confirm the fixture's exit: %v", err)
	}
}

func TestWindowsCleanupLeavesUnrelatedProcessAlive(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	unrelated := exec.Command(exe, "-test.run=^TestCommandHelper$", "--", "sleep")
	unrelated.Env = append(os.Environ(), "DEERFLOW_SANDBOX_HELPER=1")
	hideTestProcess(unrelated)
	if err := unrelated.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unrelated.Process.Kill(); _ = unrelated.Wait() }()
	b := newTestBackend(t, testConfig(t), t.TempDir())
	s := launchTask(t, b, helperRequest(t, "sleep"))
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if result := waitTask(t, b, s.ID); !result.TerminationConfirmed {
		t.Fatalf("command cleanup: %+v", result)
	}
	if !processAlive(unrelated.Process.Pid) {
		t.Fatal("cleanup terminated an unrelated process")
	}
}
