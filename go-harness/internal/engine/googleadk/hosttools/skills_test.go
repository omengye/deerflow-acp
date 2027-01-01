package hosttools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/hosttool"
	"github.com/omengye/deerflow-acp/go-harness/internal/skills"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
)

func TestNativeSkillsetUsesObservedRoleSnapshot(t *testing.T) {
	ctx := t.Context()
	ws := t.TempDir()
	root := filepath.Join(ws, "skills")
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, name := range []string{"research", "other"} {
		dir := filepath.Join(root, name)
		if err = os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		data := "---\nname: " + name + "\ndescription: Read " + name + "\n---\nPinned " + name + " instructions\n"
		if err = os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	registry, err := skills.NewRegistry(ctx, harness.SkillsConfig{Sources: []harness.SkillSource{{ID: "workspace", Root: root, Scope: harness.SkillScopeWorkspace, Workspace: ws}}}, db.DB())
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	for _, name := range []string{"research", "other"} {
		if _, err = registry.Install(ctx, "workspace", name); err != nil {
			t.Fatal(err)
		}
		if err = registry.SetEnabled(ctx, "workspace", name, true); err != nil {
			t.Fatal(err)
		}
	}
	snapshot, err := registry.Snapshot(ctx, harness.SkillSelection{Workspace: ws})
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Close()
	var observed []string
	bound := snapshot.WithReadObserver(func(_ context.Context, o skills.ReadObservation) error {
		observed = append(observed, o.Kind+"/"+o.Ref.Name)
		return nil
	})
	defer bound.Close()
	c := Config{Request: harness.RunRequest{RunID: "run", Session: harness.Session{ID: "session", CWD: ws}, RoleSkills: []string{"research"}}, Tools: []hosttool.Tool{bound.ReadFileTool()}, PermissionMode: harness.PermissionModeAuto}
	s, err := New(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Toolsets) != 1 {
		t.Fatalf("missing skillset: %v", s.Toolsets)
	}
	items, err := s.Toolsets[0].Tools(nil)
	if err != nil || len(items) != 1 || items[0].Name() != "skill" {
		t.Fatalf("unexpected aliases: %v %v", items, err)
	}
	for _, name := range []string{"load_skill", "load_skill_resource", "list_skills"} {
		if _, err = s.Source(nil, name); !errors.Is(err, harness.ErrPermissionDenied) {
			t.Fatalf("alternate skill entry point %s: %v", name, err)
		}
	}
	for _, name := range []string{"skill", "read_skill_file"} {
		if _, err = s.Prepare(ctx, harness.PermissionRequest{SessionID: "session", RunID: "run", ToolCallID: "test", ToolName: name, Arguments: []byte(`{"skill":"other","path":"SKILL.md"}`)}); !errors.Is(err, harness.ErrPermissionDenied) {
			t.Fatalf("role override %s: %v", name, err)
		}
	}
	if err = os.WriteFile(filepath.Join(root, "research", "SKILL.md"), []byte("now different"), 0600); err != nil {
		t.Fatal(err)
	}
	_, result := runWithGuard(t, s, "skill", map[string]any{"skill": "research"})
	text, _ := result["result"].(string)
	if !strings.Contains(text, "Pinned research instructions") || strings.Contains(text, "now different") || !slices.Equal(observed, []string{"skill_load/research"}) {
		t.Fatalf("load %v reads %v", result, observed)
	}
	c.Policy = harness.ToolPolicy{Allowlist: []string{"load_skill", "read_skill_file"}}
	hidden, err := New(ctx, c)
	if err != nil || len(hidden.Toolsets) != 0 || len(hidden.Tools) != 1 || hidden.Tools[0].Name() != "read_skill_file" {
		t.Fatalf("hidden skills: %v %v", hidden, err)
	}
}
