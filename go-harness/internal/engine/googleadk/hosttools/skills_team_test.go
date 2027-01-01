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

func TestTeamSkillDenialBeforeDispatch(t *testing.T) {
	ctx := t.Context()
	ws := t.TempDir()
	root := filepath.Join(ws, "skills")
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, name := range []string{"green", "blue"} {
		dir := filepath.Join(root, name)
		if err = os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		for file, body := range map[string]string{"SKILL.md": "---\nname: " + name + "\ndescription: Inspect " + name + "\n---\nprivate-" + name + "\n", "guide.txt": "private-" + name} {
			if err = os.WriteFile(filepath.Join(dir, file), []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	registry, err := skills.NewRegistry(ctx, harness.SkillsConfig{Sources: []harness.SkillSource{{ID: "workspace", Root: root, Scope: harness.SkillScopeWorkspace, Workspace: ws}}}, db.DB())
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	for _, name := range []string{"green", "blue"} {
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
		observed = append(observed, o.Ref.Name)
		return nil
	})
	defer bound.Close()
	for _, name := range []string{"skill", "read_skill_file"} {
		t.Run(name, func(t *testing.T) {
			observed = nil
			permissions := 0
			req := harness.RunRequest{
				RunID: "run", RoleSkills: []string{"green"},
				Session: harness.Session{
					ID: "session", CWD: ws,
					SessionSelection: harness.SessionSelection{
						Team: &harness.TeamBinding{BindingID: "binding", ExecutionKind: "work", ExtraTools: []string{"skill", "read_skill_file"}},
					},
				},
			}
			s, err := New(ctx, Config{Request: req, Tools: []hosttool.Tool{bound.ReadFileTool()}, PermissionMode: harness.PermissionModeFullAccess, Permission: func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
				permissions++
				return harness.AllowOnce, nil
			}})
			if err != nil {
				t.Fatal(err)
			}
			args := map[string]any{"skill": "blue"}
			if name == "read_skill_file" {
				args["path"] = "guide.txt"
			}
			var denied bool
			events, out := runWithGuard(t, s, name, args, func(_ context.Context, e harness.RunEvent) error {
				if e.Kind == "tool_end" && e.Receipt != nil && e.Receipt.State == harness.ReceiptNotExecuted && e.Receipt.FailureCode == "permission" {
					denied = true
				}
				return nil
			})
			msg, _ := out["error"].(string)
			if !denied || !slices.Equal(events, []string{"tool_start:pending", "tool_end:failed"}) || permissions != 0 || len(observed) != 0 || msg == "" || strings.Contains(msg, "private-blue") {
				t.Fatalf("denial events=%v observed=%v permissions=%d response=%v", events, observed, permissions, out)
			}
			malformed := harness.PermissionRequest{SessionID: "session", RunID: "run", ToolCallID: "other", ToolName: name, Arguments: []byte(`{"skill":null}`)}
			if _, err = s.Prepare(ctx, malformed); !errors.Is(err, harness.ErrPermissionDenied) {
				t.Errorf("invalid skill request: %v", err)
			}
			args["skill"] = "green"
			events, out = runWithGuard(t, s, name, args)
			body, _ := out["result"].(string)
			if !strings.Contains(body, "private-green") || permissions != 1 || !slices.Equal(observed, []string{"green"}) || !slices.Contains(events, "tool_execute:in_progress") {
				t.Fatalf("allowed tool events=%v observed=%v permissions=%d response=%v", events, observed, permissions, out)
			}
		})
	}
}
