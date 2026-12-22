package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	deerflow "github.com/omengye/deerflow-acp/go-harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/launch"
	"github.com/omengye/deerflow-acp/go-harness/internal/localhost"
)

func TestTeamRolePublicationAndRevisionCAS(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	defaults := deerflow.Config{DataDir: filepath.Join(dir, "data"), Provider: "openai"}
	explicit := map[string]bool{}
	source := `config_version: eino-harness-v1
models:
  - name: fixture
    provider: openai
    model: route-a
    api_key: fixture
    base_url: http://127.0.0.1:1/v1
default_model: fixture
subagents:
  enabled: false
`
	save := func(text string) (deerflow.Config, launch.ConfigSource) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		cfg := defaults
		n := 16
		parsed, err := launch.ApplyConfig(path, &cfg, &n, explicit)
		if err != nil {
			t.Fatal(err)
		}
		return cfg, parsed
	}
	cfg, applied := save(source)
	client, err := deerflow.Open(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	var mu sync.RWMutex
	reload := func(before, after string) (any, error) {
		req := localhost.ManagementRequest{Operation: "roles.reload", Fields: map[string]json.RawMessage{}}
		for k, v := range map[string]string{"expectedAppliedRevision": before, "savedRevision": after} {
			req.Fields[k], _ = json.Marshal(v)
		}
		return handleModelsReload(t.Context(), req, path, explicit, defaults, 16, 16, "", &mu, &applied, client)
	}
	before := applied.Revision
	source += "  custom_agents:\n"
	for _, name := range []string{"architect", "implementer", "reviewer"} {
		source += fmt.Sprintf("    %s:\n      description: %s\n      system_prompt: work independently\n      usage: team_only\n      tools: [read_file]\n      skills: []\n", name, name)
	}
	_, next := save(source)
	if _, err := reload("wrong", next.Revision); err == nil || applied.Revision != before {
		t.Fatal("accepted stale revision")
	}
	if client.TeamRoleRevisions()["architect"] != "" {
		t.Fatal("partial publication")
	}
	result, err := reload(before, next.Revision)
	if err != nil {
		t.Fatal(err)
	}
	current := client.TeamRoleRevisions()
	for _, name := range []string{"architect", "implementer", "reviewer"} {
		if current[name] == "" {
			t.Fatal("missing", name)
		}
	}
	if result.(map[string]any)["catalogRevision"] != client.TeamCatalogRevision() || applied.Revision != next.Revision {
		t.Fatal("published catalog mismatch")
	}
	mixed := strings.ReplaceAll(strings.ReplaceAll(source, "route-a", "route-b"), "work independently", "updated")
	_, saved := save(mixed)
	_, err = reload(next.Revision, saved.Revision)
	var mgmt *localhost.ManagementError
	if !errors.As(err, &mgmt) || mgmt.Code != "restart_required" || applied.Revision != next.Revision || current["architect"] != client.TeamRoleRevisions()["architect"] {
		t.Fatalf("mixed reload modified active catalog: %v", err)
	}
}
