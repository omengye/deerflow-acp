package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/hosttool"
	"github.com/omengye/deerflow-acp/go-harness/internal/session"
	"github.com/omengye/deerflow-acp/go-harness/internal/testutil"
)

func TestExternalDocumentVersionedIO(t *testing.T) {
	for _, configured := range []bool{false, true} {
		edit, oldKey, newKey := "edit_file", "old_text", "new_text"
		var configs []harness.BuiltinToolConfig
		if configured {
			edit, oldKey, newKey = "str_replace", "old_str", "new_str"
			for _, name := range []string{"read_file", "write_file", "str_replace", "delete_path", "move_path", "ls", "grep"} {
				configs = append(configs, harness.BuiltinToolConfig{Name: name})
			}
		}
		t.Run(edit, func(t *testing.T) {
			ctx := session.WithLocalDocuments(t.Context())
			cwd := testutil.CanonicalTempDir(t)
			external := testutil.CanonicalTempDir(t)
			doc := filepath.Join(external, "外部 report.txt")
			x := harness.Session{ID: "local", CWD: cwd, ApprovalMode: harness.ApprovalAuto}
			items, done, err := ConfiguredWorkspaceFactory(ctx, harness.RunRequest{Session: x}, configs, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer done()
			tt := map[string]hosttool.TextTool{}
			for _, item := range items {
				info, err := item.Info(ctx)
				if err != nil {
					t.Fatal(err)
				}
				tt[info.Name] = item.(hosttool.TextTool)
			}
			invoke := func(name string, args map[string]any, want bool) string {
				t.Helper()
				raw, _ := json.Marshal(args)
				if tt[name] == nil {
					t.Fatalf("tool %s unavailable", name)
				}
				got, err := tt[name].Run(ctx, string(raw))
				if (err == nil) != want {
					t.Fatalf("%s got %s err=%v", name, got, err)
				}
				return got
			}
			invoke("write_file", map[string]any{"path": doc, "content": "initial"}, true)
			invoke("write_file", map[string]any{"path": doc, "content": "blind overwrite"}, false)
			var result struct{ Version string }
			raw := invoke("read_file", map[string]any{"path": doc}, true)
			if json.Unmarshal([]byte(raw), &result) != nil || result.Version == "" || !strings.Contains(raw, "initial") {
				t.Fatal(raw)
			}
			invoke(edit, map[string]any{"path": doc, oldKey: "initial", newKey: "changed", "expected_version": result.Version}, true)
			invoke("write_file", map[string]any{"path": doc, "content": "stale", "expected_version": result.Version}, false)
			if configured {
				invoke("delete_path", map[string]any{"path": doc}, false)
				invoke("move_path", map[string]any{"source": doc, "destination": "copy"}, false)
				invoke("ls", map[string]any{"path": external}, false)
				invoke("grep", map[string]any{"path": external, "pattern": "changed"}, false)
			} else {
				invoke("list_directory", map[string]any{"path": external}, false)
			}
			if b, err := os.ReadFile(doc); err != nil || string(b) != "changed" {
				t.Fatal(string(b), err)
			}
		})
	}
}

func TestExternalDocumentAccessRequiresForegroundOrBoundTeam(t *testing.T) {
	valid := session.WithLocalDocuments(t.Context())
	root := testutil.CanonicalTempDir(t)
	doc := filepath.Join(testutil.CanonicalTempDir(t), "note.txt")
	if err := os.WriteFile(doc, []byte("text"), 0600); err != nil {
		t.Fatal(err)
	}
	x := harness.Session{ID: "local", CWD: root, ApprovalMode: harness.ApprovalFullAccess}
	check := func(ctx context.Context, wantRead, wantWrite bool) {
		t.Helper()
		paths := workspacePaths{session: x}
		for _, write := range []bool{false, true} {
			_, _, close, err := paths.document(ctx, doc, false, write)
			if err == nil {
				close()
			}
			if (err == nil) != map[bool]bool{false: wantRead, true: wantWrite}[write] {
				t.Fatalf("write=%v err=%v", write, err)
			}
		}
	}
	check(t.Context(), false, false)
	check(valid, true, true)
	x.AutomationScope = "schedule:test"
	check(valid, false, false)
	x.AutomationScope = ""
	x.Mode = "plan"
	check(valid, false, false)
	x.Mode = "default"
	x.ReadOnly = true
	check(valid, false, false)
	x.ReadOnly = false
	x.ApprovalMode = harness.ApprovalTeamTools
	x.Team = &harness.TeamBinding{ExecutionKind: "work", BindingID: "verified", ResourceIdentity: "node", ReadWorkspace: true, WriteDirectories: []string{"docs"}}
	check(t.Context(), true, false)
	x.Team.WriteDirectories = []string{"."}
	check(t.Context(), true, true)
	x.Team.StepPurpose = "review"
	check(t.Context(), false, false)
}
