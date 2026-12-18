package launch

import (
	"os"
	"path/filepath"
	"testing"

	deerflow "github.com/omengye/deerflow-acp/go-harness"
	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestApplyConfigPermissionRulesValidatesAndLoads(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	validYAML := `
local_acp:
  permission_mode: dangerous
  permission_rules:
    - action: deny
      tool: bash
      command_pattern: 'rm\s+-rf'
      note: Block recursive delete
    - action: allow
      tool: bash
      command_prefix: git status
models:
  - name: one
    provider: openai
    model: one
    api_key: test-key
`
	if err := os.WriteFile(path, []byte(validYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	var cfg deerflow.Config
	var connections int
	if _, err := ApplyConfig(path, &cfg, &connections, nil); err != nil {
		t.Fatalf("ApplyConfig valid rules failed: %v", err)
	}
	if len(cfg.PermissionRules) != 2 || cfg.PermissionRules[0].Action != harness.PermissionActionDeny || cfg.PermissionRules[1].CommandPrefix != "git status" {
		t.Fatalf("unexpected loaded permission rules: %+v", cfg.PermissionRules)
	}

	invalidYAML := `
local_acp:
  permission_rules:
    - action: deny
      tool: bash
      command_pattern: '[unclosed'
models:
  - name: one
    provider: openai
    model: one
    api_key: test-key
`
	if err := os.WriteFile(path, []byte(invalidYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	var badCfg deerflow.Config
	if _, err := ApplyConfig(path, &badCfg, &connections, nil); err == nil {
		t.Fatalf("expected invalid regex in permission_rules to fail")
	}
}
