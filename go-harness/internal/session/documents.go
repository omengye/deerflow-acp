package session

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

type localDocumentsKey struct{}

// Local document access is attached to the authenticated foreground request,
// not to a persisted session which another transport can later resume.
func WithLocalDocuments(ctx context.Context) context.Context {
	return context.WithValue(ctx, localDocumentsKey{}, true)
}

func AllowsDocument(ctx context.Context, x harness.Session, write bool) bool {
	if x.TeamControlled() {
		return x.TeamDocumentAllowed(write)
	}
	return ctx.Value(localDocumentsKey{}) == true && x.UsesSessionApproval() && x.PermissionScope() == "" && x.Mode != "plan" && !x.IsReadOnly()
}

// ValidDocumentPath rejects device names, ambiguous components and traversal
// before a team target can be sent to the coordinator.
func ValidDocumentPath(path string) bool {
	_, ok := documentParts(path)
	return ok
}

func documentParts(path string) ([]string, bool) {
	volume := filepath.VolumeName(path)
	if !filepath.IsAbs(path) || strings.HasPrefix(strings.ReplaceAll(path, "\\", "/"), "//") || strings.ContainsAny(path[len(volume):], ":\x00") || strings.HasSuffix(path, string(filepath.Separator)) {
		return nil, false
	}
	rel := strings.TrimLeft(filepath.ToSlash(path[len(volume):]), "/")
	if !filepath.IsLocal(rel) || strings.ContainsAny(rel, "*?") {
		return nil, false
	}
	parts := strings.Split(rel, "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." || strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ") {
			return nil, false
		}
	}
	return parts, true
}

// OpenDocument confines the actual operation to one regular file in its
// pinned parent. Never turn an external filename into a new workspace root.
// Resolve each component through the preceding handle, rejecting redirects.
func OpenDocument(path string) (*os.Root, string, error) {
	fail := func() (*os.Root, string, error) { return nil, "", harness.ErrPermissionDenied }
	parts, ok := documentParts(path)
	if !ok {
		return fail()
	}
	root, err := os.OpenRoot(filepath.VolumeName(path) + string(filepath.Separator))
	if err != nil {
		return nil, "", err
	}
	for _, component := range parts[:len(parts)-1] {
		info, err := root.Lstat(component)
		if err != nil {
			root.Close()
			return nil, "", err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			root.Close()
			return fail()
		}
		next, err := root.OpenRoot(component)
		root.Close()
		if err != nil {
			return nil, "", err
		}
		opened, err := next.Stat(".")
		if err != nil || !os.SameFile(opened, info) {
			next.Close()
			return fail()
		}
		root = next
	}
	name := parts[len(parts)-1]
	info, err := root.Lstat(name)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		root.Close()
		return nil, "", err
	}
	if info != nil && !info.Mode().IsRegular() {
		root.Close()
		return fail()
	}
	return root, name, nil
}

// A shell receives ordinary path strings, not open handles. Check literal
// document targets after approval and immediately before dispatch.
func CheckShellDocuments(ctx context.Context, x harness.Session, p harness.PermissionRequest) error {
	switch p.ToolName {
	case "bash", "powershell", "pwsh", "execute":
	default:
		return nil
	}
	if !x.TeamControlled() && !AllowsDocument(ctx, x, false) {
		return nil
	}
	for _, a := range p.DocumentAccessesIn(x.CWD) {
		if !a.Outside(x.CWD) {
			continue
		}
		if !AllowsDocument(ctx, x, a.Write) {
			return harness.ErrPermissionDenied
		}
		root, _, err := OpenDocument(a.Path)
		if err != nil {
			return err
		}
		root.Close()
	}
	return nil
}
