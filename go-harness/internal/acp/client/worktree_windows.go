//go:build windows

package client

import (
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

// CreateProcessW and some Git helpers retain legacy cwd or GIT_DIR limits.
// An NTFS short name identifies the same directory without a junction, drive
// mapping or changes to the repository. ACP still receives the canonical cwd.
func processDirectory(path string) string {
	if len(path) < 180 {
		return path
	}
	short := windowsPathName(path, windows.GetShortPathName)
	if len(short) < len(path) {
		return short
	}
	return path
}

func normalizeGitPath(path string) string {
	return windowsPathName(path, windows.GetLongPathName)
}

func extendedWindowsPath(path string) string {
	long := filepath.Clean(path)
	if !strings.HasPrefix(long, `\\?\`) {
		if strings.HasPrefix(long, `\\`) {
			long = `\\?\UNC\` + strings.TrimPrefix(long, `\\`)
		} else {
			long = `\\?\` + long
		}
	}
	return long
}

func windowsPathName(path string, query func(*uint16, *uint16, uint32) (uint32, error)) string {
	in, err := windows.UTF16PtrFromString(extendedWindowsPath(path))
	if err != nil {
		return path
	}
	n, err := query(in, nil, 0)
	if err != nil || n == 0 {
		return path
	}
	out := make([]uint16, n)
	n, err = query(in, &out[0], uint32(len(out)))
	if err != nil || n == 0 || int(n) >= len(out) {
		return path
	}
	short := windows.UTF16ToString(out[:n])
	if strings.HasPrefix(short, `\\?\UNC\`) {
		short = `\\` + strings.TrimPrefix(short, `\\?\UNC\`)
	} else {
		short = strings.TrimPrefix(short, `\\?\`)
	}
	return filepath.Clean(short)
}

func hideGitWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
}
