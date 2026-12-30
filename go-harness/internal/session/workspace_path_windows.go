package session

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// EvalSymlinks can leave a directory junction in the path. Resolve the open
// directory so changing the junction later cannot move an existing grant.
func resolveWorkspacePath(path string) (string, error) {
	dir, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer dir.Close()
	buf := make([]uint16, 512)
	for {
		n, err := windows.GetFinalPathNameByHandle(windows.Handle(dir.Fd()), &buf[0], uint32(len(buf)), 0)
		if err != nil {
			return "", err
		}
		if n >= uint32(len(buf)) {
			buf = make([]uint16, n+1)
			continue
		}
		real := windows.UTF16ToString(buf[:n])
		if share, ok := strings.CutPrefix(real, "\\\\?\\UNC\\"); ok {
			real = "\\\\" + share
		} else if local, ok := strings.CutPrefix(real, "\\\\?\\"); ok && filepath.IsAbs(local) {
			real = local
		}
		if !filepath.IsAbs(real) {
			return "", os.ErrInvalid
		}
		return filepath.Clean(real), nil
	}
}
