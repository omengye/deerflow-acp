package harness

import (
	"encoding/json"
	"path/filepath"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/internal/toolargs"
)

const OutputAlias = "/mnt/user-data/outputs/"

// PresentationPaths is shared by approval and dispatch. Accept one spelling
// of the array so that both check the same files, including multi-file calls.
func PresentationPaths(raw json.RawMessage) ([]string, bool) {
	if len(raw) > 64<<10 {
		return nil, false
	}
	fields, ok := toolargs.Object(raw)
	var paths []string
	if !ok || len(fields) != 1 || json.Unmarshal(fields["paths"], &paths) != nil || len(paths) == 0 || len(paths) > 16 {
		return nil, false
	}
	for _, path := range paths {
		if strings.TrimSpace(path) == "" || len(path) > 4096 || strings.ContainsRune(path, 0) {
			return nil, false
		}
	}
	return paths, true
}

// OutputRelativePath resolves all accepted spellings against the same output
// root. The asset store also opens and checks the file under a pinned root.
func OutputRelativePath(cwd, path string) (string, bool) {
	root := filepath.Join(cwd, ".deerflow", "outputs")
	if strings.HasPrefix(path, OutputAlias) {
		path = filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(path, OutputAlias)))
	} else if !filepath.IsAbs(path) {
		local := filepath.Clean(filepath.FromSlash(path))
		if strings.HasPrefix(local, filepath.Join(".deerflow", "outputs")+string(filepath.Separator)) {
			path = filepath.Join(cwd, local)
		} else {
			path = filepath.Join(root, local)
		}
	}
	rel, err := filepath.Rel(root, path)
	return rel, err == nil && filepath.IsLocal(rel) && rel != "."
}

func OrdinaryOutput(cwd, path string) (string, bool) {
	rel, ok := OutputRelativePath(cwd, path)
	if !ok || sensitiveResource.MatchString(filepath.ToSlash(rel)) {
		return "", false
	}
	return rel, true
}
