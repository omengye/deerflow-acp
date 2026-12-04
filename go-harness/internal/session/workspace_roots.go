package session

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

// Directory identities are captured at attachment and checked before each new
// tool operation. Keeping them connection-local prevents implicit grants on resume.
type Directory struct {
	Path      string
	requested string
	identity  os.FileInfo
}

func AdditionalDirectories(cwd string, paths []string) ([]Directory, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	primary, err := NormalizeWorkspace(cwd)
	if err != nil {
		return nil, err
	}
	dirs := make([]Directory, 0, len(paths))
	seen := map[string]bool{}
	for _, path := range paths {
		canonical, err := NormalizeWorkspace(path)
		if err != nil {
			return nil, err
		}
		if SameWorkspace(primary, canonical) || seen[workspaceKey(canonical)] {
			continue
		}
		info, err := os.Lstat(canonical)
		if err != nil || !info.IsDir() {
			return nil, fmt.Errorf("%w: additional directory is unavailable", harness.ErrInvalidInput)
		}
		dirs = append(dirs, Directory{Path: canonical, requested: filepath.Clean(path), identity: info})
		seen[workspaceKey(canonical)] = true
	}
	return dirs, nil
}

func workspaceKey(path string) string {
	if runtime.GOOS == "windows" {
		return strings.ToLower(path)
	}
	return path
}

type WorkspaceRoots struct {
	mu       sync.RWMutex
	sessions map[string][]Directory
}
type rootsKey struct{}

func (r *WorkspaceRoots) Context(ctx context.Context) context.Context {
	return context.WithValue(ctx, rootsKey{}, r)
}

func RootsFromContext(ctx context.Context) *WorkspaceRoots {
	roots, _ := ctx.Value(rootsKey{}).(*WorkspaceRoots)
	return roots
}

func (r *WorkspaceRoots) Clear() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sessions = nil
}

func (r *WorkspaceRoots) Replace(id string, dirs []Directory) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(dirs) == 0 {
		delete(r.sessions, id)
		return
	}
	if r.sessions == nil {
		r.sessions = make(map[string][]Directory)
	}
	r.sessions[id] = dirs
}

func (r *WorkspaceRoots) directories(id string) []Directory {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.sessions[id]
}

func (r *WorkspaceRoots) Paths(id string) []string {
	var paths []string
	for _, dir := range r.directories(id) {
		paths = append(paths, dir.Path)
	}
	return paths
}

// RelativeInside checks whether target lies at or under base and returns the
// local relative path. On Windows, directory comparisons are case-insensitive.
func RelativeInside(base, target string) (string, bool) {
	cleanBase := filepath.Clean(base)
	cleanTarget := filepath.Clean(target)
	if runtime.GOOS == "windows" {
		if strings.EqualFold(cleanBase, cleanTarget) {
			return ".", true
		}
		prefix := cleanBase
		if !strings.HasSuffix(prefix, string(filepath.Separator)) {
			prefix += string(filepath.Separator)
		}
		if len(cleanTarget) > len(prefix) && strings.EqualFold(cleanTarget[:len(prefix)], prefix) {
			rel := cleanTarget[len(prefix):]
			if filepath.IsLocal(rel) {
				return rel, true
			}
		}
		return "", false
	}
	rel, err := filepath.Rel(cleanBase, cleanTarget)
	if err != nil || !filepath.IsLocal(rel) {
		return "", false
	}
	return rel, true
}

// OpenAdditional returns nil when path is outside the active extra roots. The
// caller owns the returned handle. All subsequent access is relative to os.Root.
func (r *WorkspaceRoots) OpenAdditional(id, path string) (*os.Root, string, error) {
	if !filepath.IsAbs(path) {
		return nil, "", nil
	}
	for _, dir := range r.directories(id) {
		rel, ok := RelativeInside(dir.Path, path)
		if !ok {
			rel, ok = RelativeInside(dir.requested, path)
			if !ok {
				continue
			}
		}
		root, err := os.OpenRoot(dir.Path)
		if err != nil {
			return nil, "", err
		}
		opened, err := root.Stat(".")
		if err != nil || !os.SameFile(opened, dir.identity) {
			root.Close()
			return nil, "", fmt.Errorf("%w: additional workspace directory was replaced", harness.ErrInvalidInput)
		}
		return root, rel, nil
	}
	return nil, "", nil
}
