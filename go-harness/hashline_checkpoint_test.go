package deerflow

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/mcp"
	"github.com/omengye/deerflow-acp/go-harness/internal/skills"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
)

func TestHashlineExtensionPinsLegacyAndAutomaticContract(t *testing.T) {
	ctx := t.Context()
	workspace, cfg := skillFixture(t)
	db, err := sqlite.Open(filepath.Join(cfg.DataDir, "pins.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	registry, err := skills.NewRegistry(ctx, cfg.Skills, db.DB())
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	manager, err := mcp.New(harness.MCPPolicy{})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	req := harness.RunRequest{Session: harness.Session{ID: "hashline", CWD: workspace}}
	factory := extensionFactory(cfg, manager, registry, nil)
	check := func(pinned json.RawMessage, want bool) json.RawMessage {
		t.Helper()
		run, err := factory(ctx, req, pinned)
		if err != nil {
			t.Fatal(err)
		}
		defer run.Cleanup()
		for _, item := range run.Tools {
			info, err := item.Info(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if info.Name == "edit_file" {
				if strings.Contains(info.Description, "anchors") != want {
					t.Fatalf("expected anchored editor=%v", want)
				}
				return run.State
			}
		}
		t.Fatal("editor missing")
		return nil
	}
	t.Setenv("DEERFLOW_HASHLINE", "off")
	old := check(nil, false)
	if strings.Contains(string(old), `"hashline"`) {
		t.Fatal("old exact-only snapshot should omit the field")
	}
	t.Setenv("DEERFLOW_HASHLINE", "")
	check(old, false)
	current := check(nil, true)
	t.Setenv("DEERFLOW_HASHLINE", "off")
	check(current, true)
}
