package permissionreview

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

type reviewSnapshot struct {
	ref     harness.SkillRef
	files   map[string]string
	reads   int
	corrupt bool
}

func (s *reviewSnapshot) Refs() []harness.SkillRef { return []harness.SkillRef{s.ref} }
func (s *reviewSnapshot) Files(_ context.Context, _ string) ([]harness.SkillFileInfo, error) {
	var out []harness.SkillFileInfo
	for name, data := range s.files {
		out = append(out, harness.SkillFileInfo{Path: name, Hash: Digest(data), Bytes: int64(len(data))})
	}
	return out, nil
}
func (s *reviewSnapshot) ReadFile(_ context.Context, _ string, name string) ([]byte, error) {
	s.reads++
	if s.corrupt {
		return []byte("a changed script"), nil
	}
	return []byte(s.files[name]), nil
}

func TestPinnedSkillEvidence(t *testing.T) {
	const entry = "scripts/main.py"
	for _, tc := range []struct{ name, detail string }{
		{"valid", ""}, {"wrong-name", "script_unseen"}, {"wrong-version", "script_unseen"}, {"missing-entry", "script_unseen"},
		{"no-source", "script_unseen"}, {"another-run", "script_unseen"}, {"another-session", "script_unseen"}, {"another-call", "script_unseen"}, {"changed-argv", "script_unseen"},
		{"mcp", "invalid_arguments"}, {"untrusted", "invalid_arguments"}, {"external", "invalid_arguments"}, {"human", "invalid_arguments"},
		{"plan-missing", "invalid_arguments"}, {"vault", "script_sensitive"}, {"credential", "script_sensitive"}, {"traversal", "script_path_invalid"}, {"private-path", "script_path_invalid"},
		{"blocked-helper", "script_read_denied"}, {"too-big", "script_too_large"}, {"too-many", "script_limit_exceeded"}, {"compiled", "script_dynamic_import"},
		{"bad-hash", "script_unreadable"}, {"invalid-utf8", "script_unreadable"}, {"nul", "script_unreadable"}, {"sensitive", "script_sensitive"}, {"destructive", "script_destructive"}, {"dynamic", "script_dynamic_import"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			version := Digest("package")
			s := &reviewSnapshot{ref: harness.SkillRef{Name: "demo", Version: version, Hash: version}, files: map[string]string{
				entry: "from util import lookup\nprint(lookup())", "scripts/util/__init__.py": "def lookup(): return 'ok'", "examples/unrelated.py": "print('unrelated')", "scripts/map.json": "{}",
			}}
			p := harness.PermissionRequest{RunID: "run", SessionID: "session", ToolCallID: "call", ToolName: "skill_run", TrustedBuiltin: true}
			args := map[string]any{"action": "run", "name": "demo", "path": entry, "pinned_version": version, "secret_plan": map[string]any{}}
			switch tc.name {
			case "wrong-name":
				args["name"] = "other"
			case "wrong-version":
				args["pinned_version"] = Digest("other")
			case "missing-entry":
				delete(s.files, entry)
			case "mcp":
				p.MCPServer = "external"
			case "untrusted":
				p.TrustedBuiltin = false
			case "external":
				p.ExternalACPParentID = "remote"
			case "human":
				p.RequiresHuman = true
			case "plan-missing":
				delete(args, "secret_plan")
			case "vault":
				args["secret_plan"] = map[string]any{"read": map[string]string{"ENV": "name"}}
			case "credential":
				args["credential"] = map[string]string{"service": "demo"}
			case "traversal":
				args["path"] = "../other.py"
			case "private-path":
				s.files["scripts/.ssh/config.py"] = "pass"
			case "too-big":
				s.files[entry] = strings.Repeat("a", (24<<10)+1)
			case "too-many":
				s.files["scripts/1.py"] = "pass"
				s.files["scripts/2.py"] = "pass"
				s.files["scripts/3.py"] = "pass"
			case "compiled":
				s.files["Scripts/hidden.pyd"] = "opaque"
			case "bad-hash":
				s.corrupt = true
			case "invalid-utf8":
				s.files[entry] = "\xff"
			case "nul":
				s.files[entry] = "print(1)\x00"
			case "sensitive":
				s.files["scripts/util/__init__.py"] = "import os\nprint(os.environ['API_KEY'])"
			case "destructive":
				s.files[entry] = "import os\nos.remove('important')"
			case "dynamic":
				s.files["scripts/util/__init__.py"] = "import importlib\nimportlib.import_module(name)"
			}
			p.Arguments, _ = json.Marshal(args)
			ctx := WithSkillSource(t.Context(), p, s)
			switch tc.name {
			case "another-run":
				p.RunID = "other"
			case "another-session":
				p.SessionID = "other"
			case "another-call":
				p.ToolCallID = "other"
			case "changed-argv":
				args["args"] = []string{"new"}
				p.Arguments, _ = json.Marshal(args)
			case "no-source":
				ctx = t.Context()
			}
			scripts, detail := SkillScripts(ctx, p, func(r harness.SkillRef, f harness.SkillFileInfo) bool {
				return r == s.ref && (tc.name != "blocked-helper" || f.Path == entry)
			})
			if detail != tc.detail || detail != "" && scripts != nil {
				t.Fatalf("detail %q scripts %d, want %q", detail, len(scripts), tc.detail)
			}
			if detail == "" && (len(scripts) != 2 || scripts[entry] != s.files[entry] || scripts["scripts/util/__init__.py"] == "" || s.reads != 2) {
				t.Errorf("incorrect source selection: %v", scripts)
			}
			if (detail == "script_unseen" || detail == "script_read_denied" || detail == "invalid_arguments" || tc.name == "vault" || tc.name == "credential") && s.reads != 0 {
				t.Error("file read before authorization")
			}
		})
	}
}

func TestSkillArgumentsNeverLoadWorkspaceScript(t *testing.T) {
	for _, args := range []string{"side.py", "rm -rf data", "import(name)"} {
		p := harness.PermissionRequest{ToolName: "skill_run", TrustedBuiltin: true}
		p.Arguments, _ = json.Marshal(map[string]any{"action": "run", "name": "demo", "path": "main.py", "args": []string{args}})
		op, detail := OperationWithReason(harness.Session{CWD: t.TempDir()}, p, nil, OperationOptions{AllowWorkspaceScripts: true, AllowRead: func(string) bool { t.Error("unexpected workspace read"); return true }, SkillScripts: func() (map[string]string, string) { t.Error("risky argument reached script loading"); return nil, "" }})
		if detail == "" || len(op.Scripts) != 0 || len(op.SkillScripts) != 0 {
			t.Errorf("unexpected review: %+v", op)
		}
	}
}
