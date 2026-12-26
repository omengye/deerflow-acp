package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudwego/eino/components/tool"
	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestHashlineAutomaticSourceFilesAndPinnedMode(t *testing.T) {
	t.Setenv("DEERFLOW_HASHLINE", "")
	dir := t.TempDir()
	ctx := t.Context()
	req := harness.RunRequest{Session: harness.Session{CWD: dir}}
	for _, name := range []string{"source.GO", "script.ps1", "Dockerfile", "notes.md", "report.log"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("a\nb\nc\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, migrated := range []bool{false, true} {
		var config []harness.BuiltinToolConfig
		if migrated {
			config = []harness.BuiltinToolConfig{{Name: "read_file"}, {Name: "str_replace"}}
		}
		for _, restricted := range []bool{false, true} {
			req.Session.ReadOnly = restricted
			t.Setenv("DEERFLOW_HASHLINE", "auto")
			items, closeTools, err := ConfiguredWorkspaceFactory(ctx, req, config, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer closeTools()
			t.Setenv("DEERFLOW_HASHLINE", "off") // must not change the active tools
			for _, item := range items {
				info, err := item.Info(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if info.Name != "read_file" {
					continue
				}
				for name, code := range map[string]bool{"source.GO": true, "script.ps1": true, "Dockerfile": true, "notes.md": false, "report.log": false} {
					input, _ := json.Marshal(map[string]string{"path": name})
					raw, err := item.(tool.InvokableTool).InvokableRun(ctx, string(input))
					if err != nil || strings.Contains(raw, `"anchors"`) != (code && !restricted) {
						t.Fatalf("read %s: migrated=%v restricted=%v result=%s err=%v", name, migrated, restricted, raw, err)
					}
				}
			}
		}
	}
	req.Session.ReadOnly = false
	if WorkspaceHashline(req, harness.ToolPolicy{}, nil) != HashlineOff {
		t.Fatal("explicit off")
	}
	t.Setenv("DEERFLOW_HASHLINE", "")
	if WorkspaceHashline(req, harness.ToolPolicy{Allowlist: []string{"read_file"}}, nil) != HashlineOff {
		t.Fatal("no editor available")
	}
	req.Session.Mode = "plan"
	if WorkspaceHashline(req, harness.ToolPolicy{}, nil) != HashlineOff {
		t.Fatal("plan mode")
	}
}

func TestHashlineAtomicMixedEndings(t *testing.T) {
	t.Setenv("DEERFLOW_HASHLINE", "1")
	original := "重复\r\n中间\r\n重复\r\n结尾"
	refs := lineAnchors(original, 0, len(original))
	if len(refs) != 4 || refs[0] == refs[2] || lineAnchors(original, 1, 9) != nil {
		t.Fatal(refs)
	}
	a, b := "替换\n追加", "尾部"
	first := lineEdit{Start: refs[0], End: refs[1], Text: &a}
	last := lineEdit{Start: refs[3], Text: &b}
	got, err := replaceLines(t.Context(), original, []lineEdit{last, first})
	if err != nil || got != "替换\r\n追加\r\n重复\r\n尾部" {
		t.Fatalf("%q %v", got, err)
	}
	for _, bad := range []lineEdit{
		{Start: refs[1], Text: &a}, {Start: refs[2] + "x", Text: &b}, {Start: refs[3], End: refs[2], Text: &a}, {Start: refs[3]}, {Start: "1#stale", Text: &b},
	} {
		if v, err := replaceLines(t.Context(), original, []lineEdit{first, bad}); err == nil || v != "" {
			t.Fatalf("partial result %q", v)
		}
	}
	if err = json.Unmarshal([]byte(`{"start":"a","start":"b","text":"x"}`), &first); err == nil {
		t.Fatal("duplicate fields accepted")
	}
}
func TestHashlineWorkspaceContract(t *testing.T) {
	t.Setenv("DEERFLOW_HASHLINE", "1")
	for _, migrated := range []bool{false, true} {
		name := "edit_file"
		var configs []harness.BuiltinToolConfig
		if migrated {
			name = "str_replace"
			configs = []harness.BuiltinToolConfig{{Name: "read_file"}, {Name: name}}
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "a.txt")
			original := "first\r\n重复\r\n重复\r\nlast"
			if err := os.WriteFile(path, []byte(original), 0600); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			tools, close, err := ConfiguredWorkspaceFactory(ctx, harness.RunRequest{Session: harness.Session{CWD: dir}}, configs, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer close()
			selected := map[string]tool.InvokableTool{}
			for _, entry := range tools {
				info, err := entry.Info(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if info.Name == name || info.Name == "read_file" {
					selected[info.Name] = entry.(tool.InvokableTool)
				}
			}
			if selected[name] == nil || selected["read_file"] == nil {
				t.Fatal("missing tools")
			}
			result, err := selected["read_file"].InvokableRun(ctx, `{"path":"a.txt"}`)
			var page struct {
				Version string
				Anchors []string
			}
			if err != nil || json.Unmarshal([]byte(result), &page) != nil || len(page.Anchors) != 4 {
				t.Fatalf("read %s %v", result, err)
			}
			edits := []map[string]string{{"start": page.Anchors[1], "text": "甲"}, {"start": "4#invalid", "text": "乙"}}
			params := map[string]any{"path": "a.txt", "expected_version": page.Version, "edits": edits}
			invoke := func() error {
				raw, _ := json.Marshal(params)
				_, err := selected[name].InvokableRun(ctx, string(raw))
				return err
			}
			check := func(want string) {
				t.Helper()
				got, err := os.ReadFile(path)
				if err != nil || string(got) != want {
					t.Fatalf("%q error %v", got, err)
				}
			}
			if err = invoke(); err == nil {
				t.Fatal("accepted stale line")
			}
			check(original)
			edits[1]["start"] = page.Anchors[3]
			if err = invoke(); err != nil {
				t.Fatal(err)
			}
			want := "first\r\n甲\r\n重复\r\n乙"
			check(want)
			if err = invoke(); err == nil || !strings.Contains(err.Error(), "file_version_conflict") {
				t.Fatal(err)
			}
			check(want)
			delete(params, "edits")
			params["expected_version"] = fileVersion(want)
			if migrated {
				params["old_str"], params["new_str"] = "甲", "A"
			} else {
				params["old_text"], params["new_text"] = "甲", "A"
			}
			if err = invoke(); err != nil {
				t.Fatal(err)
			}
			check(strings.Replace(want, "甲", "A", 1))
		})
	}
}
