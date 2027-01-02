// Package testutil provides fixtures shared by internal regression tests.
package testutil

import (
	"errors"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"
)

// CanonicalTempDir mirrors session attachment for fixtures that bypass the
// public service. Windows TEMP may contain 8.3 aliases; macOS may use symlinks.
func CanonicalTempDir(t testing.TB) string {
	t.Helper()
	path, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// RemoveAfterExit retries only Windows file locks that can outlive Cmd.Wait.
// Callers must wait for every process using the fixture before removing it.
func RemoveAfterExit(path string, remove func(string) error) error {
	if runtime.GOOS != "windows" {
		return remove(path)
	}
	const (
		accessDenied     = syscall.Errno(5)  // ERROR_ACCESS_DENIED
		sharingViolation = syscall.Errno(32) // ERROR_SHARING_VIOLATION
	)
	deadline := time.Now().Add(10 * time.Second)
	for delay := 10 * time.Millisecond; ; delay = min(2*delay, 200*time.Millisecond) {
		err := remove(path)
		locked := errors.Is(err, accessDenied) || errors.Is(err, sharingViolation)
		if !locked || time.Now().After(deadline) {
			return err
		}
		time.Sleep(delay)
	}
}
