package launch

import (
	"os"
	"path/filepath"
	"testing"

	deerflow "github.com/omengye/deerflow-acp/go-harness"
	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestApplyOutputTokenPolicy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	raw := `default_model: first
local_acp:
  max_output_tokens: 16384
models:
  - name: first
    provider: openai
    model: first-id
    base_url: https://proxy.example/v1
    output_token_parameter: max_tokens
  - name: second
    provider: openai
    model: second-id
    base_url: https://other.example/v1
    output_token_parameter: max_completion_tokens
`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	var cfg deerflow.Config
	connections := 0
	source, err := ApplyConfig(path, &cfg, &connections, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.OutputTokenParameter != harness.OutputTokensLegacy || cfg.ModelRoutes["deerflow-config:second"].OutputTokenParameter != harness.OutputTokensCompletion {
		t.Fatalf("output policy not loaded: default=%s routes=%v budget=%+v", cfg.OutputTokenParameter, cfg.ModelRoutes, cfg.Budget)
	}
	if field, exists := source.Settings.Fields["/runtime/max_output_tokens"]; exists {
		t.Fatalf("applied=%+v", field)
	}
	cfg.OutputTokenParameter = harness.OutputTokensCompletion
	_, err = ApplyConfig(path, &cfg, &connections, map[string]bool{"output-token-parameter": true})
	if err != nil || cfg.OutputTokenParameter != harness.OutputTokensCompletion {
		t.Fatalf("CLI output token parameter override lost: parameter=%s err=%v", cfg.OutputTokenParameter, err)
	}
}

func TestOutputTokenPolicyDoesNotCrossBackendOverride(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("models:\n  - name: first\n    provider: openai\n    model: first-id\n    base_url: https://copilot.tencent.com/v2\n    output_token_parameter: max_tokens\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := deerflow.Config{BaseURL: "https://api.openai.com/v1"}
	connections := 0
	if _, err := ApplyConfig(path, &cfg, &connections, map[string]bool{"base-url": true}); err != nil {
		t.Fatal(err)
	}
	if cfg.OutputTokenParameter != "" {
		t.Fatalf("carried model policy to another backend: %s", cfg.OutputTokenParameter)
	}
}
