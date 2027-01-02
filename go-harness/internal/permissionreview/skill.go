package permissionreview

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

type skillSnapshot interface {
	Refs() []harness.SkillRef
	Files(context.Context, string) ([]harness.SkillFileInfo, error)
	ReadFile(context.Context, string, string) ([]byte, error)
}

type skillSourceKey struct{}
type skillSource struct {
	run, session, call, args string
	snapshot                 skillSnapshot
}

// WithSkillSource binds the role's immutable read capability to a single
// prepared call. It must never be serialized in a request or checkpoint.
func WithSkillSource(ctx context.Context, p harness.PermissionRequest, snapshot skillSnapshot) context.Context {
	return context.WithValue(ctx, skillSourceKey{}, skillSource{p.RunID, p.SessionID, p.ToolCallID, Digest(string(p.Arguments)), snapshot})
}

// SkillScripts is invoked only after policy and remembered grants. The native
// runner separately verifies pinned_version, the manifest and file hashes on
// dispatch. Neither the installation directory nor CWD is an evidence source.
func SkillScripts(ctx context.Context, p harness.PermissionRequest, canRead func(harness.SkillRef, harness.SkillFileInfo) bool) (map[string]string, string) {
	var in struct {
		Action, Name, Path  string
		Version             string                     `json:"pinned_version"`
		Plan                map[string]json.RawMessage `json:"secret_plan"`
		Credential, Secrets json.RawMessage
	}
	if !p.TrustedBuiltin || p.ToolName != "skill_run" || p.MCPServer != "" || p.MCPTool != "" || p.ExternalACPParentID != "" ||
		p.RequiresHuman || p.CredentialScope != nil || p.CredentialTarget != "" ||
		json.Unmarshal(p.Arguments, &in) != nil || in.Name == "" || in.Version == "" || in.Plan == nil {
		return nil, "invalid_arguments"
	}
	if len(in.Plan) > 0 || in.Credential != nil || in.Secrets != nil {
		return nil, "script_sensitive"
	}
	if in.Action == "check" && in.Path == "" {
		return nil, "" // Host-owned interpreter and package probe only.
	}
	if in.Action != "run" || !validSkillPath(in.Path) || !strings.EqualFold(path.Ext(in.Path), ".py") {
		return nil, "script_path_invalid"
	}
	src, ok := ctx.Value(skillSourceKey{}).(skillSource)
	if !ok || src.snapshot == nil || p.RunID == "" || p.SessionID == "" || p.ToolCallID == "" ||
		src.run != p.RunID || src.session != p.SessionID || src.call != p.ToolCallID || src.args != Digest(string(p.Arguments)) {
		return nil, "script_unseen"
	}
	var ref harness.SkillRef
	for _, r := range src.snapshot.Refs() {
		if r.Name == in.Name && r.Version == in.Version && r.Hash == in.Version {
			ref = r
			break
		}
	}
	if ref.Name == "" {
		return nil, "script_unseen"
	}
	files, err := src.snapshot.Files(ctx, in.Name)
	if err != nil {
		return nil, "script_unreadable"
	}
	// skillrun starts Python in isolated mode, adding the entrypoint's
	// directory to sys.path. Include local helpers and nested Python packages
	// even if they shadow a standard module. Reject opaque importable code.
	dir, _ := path.Split(in.Path)
	// Also cover case-insensitive staging filesystems.
	dir = strings.ToLower(dir)
	var selected []harness.SkillFileInfo
	found := false
	for _, file := range files {
		if !strings.HasPrefix(strings.ToLower(file.Path), dir) {
			continue
		}
		switch strings.ToLower(path.Ext(file.Path)) {
		case ".pyc", ".pyo", ".pyd", ".so", ".dll", ".dylib", ".pyz":
			return nil, "script_dynamic_import"
		case ".py":
		default:
			continue
		}
		if !validSkillPath(file.Path) {
			return nil, "script_path_invalid"
		}
		if len(selected) >= 4 {
			return nil, "script_limit_exceeded"
		}
		if file.Bytes > 24<<10 {
			return nil, "script_too_large"
		}
		found = found || file.Path == in.Path
		selected = append(selected, file)
	}
	if !found {
		return nil, "script_unseen"
	}
	for _, file := range selected {
		if canRead == nil || !canRead(ref, file) {
			return nil, "script_read_denied"
		}
	}
	out := make(map[string]string, len(selected))
	for _, file := range selected {
		data, err := src.snapshot.ReadFile(ctx, in.Name, file.Path)
		if err != nil || int64(len(data)) != file.Bytes || !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 || Digest(string(data)) != file.Hash {
			return nil, "script_unreadable"
		}
		if detail := scriptContentDetail("", file.Path, string(data), false); detail != "" {
			return nil, detail
		}
		out[file.Path] = string(data)
	}
	return out, ""
}

func validSkillPath(name string) bool {
	return fs.ValidPath(name) && !strings.ContainsAny(name, "\\:\x00") && !sensitive.MatchString(name) && !secretAccess.MatchString(name)
}
