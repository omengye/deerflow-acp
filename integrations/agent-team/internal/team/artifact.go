package team

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// ValidArtifactPath checks the wire format without resolving remote paths on
// the coordinator. The daemon opens files relative to its workspace root.
func ValidArtifactPath(target string) bool {
	if !fs.ValidPath(target) || target == "." || strings.ContainsAny(target, "\\:\x00") {
		return false
	}
	for part := range strings.SplitSeq(target, "/") {
		if strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ") {
			return false
		}
	}
	return true
}

// ArtifactKey identifies one local write target across profiles using the
// same workspace. Only canonical relative paths can be granted or approved.
func ArtifactKey(workspace, target string) (string, error) {
	if !filepath.IsAbs(workspace) || !ValidArtifactPath(target) || !filepath.IsLocal(filepath.FromSlash(target)) {
		return "", Invalid("use a workspace-relative artifact path")
	}
	base, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		return "", err
	}
	full := base
	for _, part := range strings.Split(target, "/") {
		full = filepath.Join(full, part)
		info, err := os.Lstat(full)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		if err == nil && info.Mode()&os.ModeSymlink != 0 {
			return "", Invalid("artifact paths cannot follow symbolic links")
		}
	}
	if runtime.GOOS == "windows" {
		full = strings.ToLower(full)
	}
	return full, nil
}
