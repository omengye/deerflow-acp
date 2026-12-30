//go:build !windows

package session

import "path/filepath"

func resolveWorkspacePath(path string) (string, error) {
	return filepath.EvalSymlinks(path)
}
