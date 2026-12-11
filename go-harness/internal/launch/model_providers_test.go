package launch

import (
	"os"
	"path/filepath"
	"testing"

	deerflow "github.com/omengye/deerflow-acp/go-harness"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/testutil"
)

func TestConfiguredModelRoutesInheritProviderConnections(t *testing.T) {
	t.Setenv("SHARED_MODEL_FIXTURE", "fixture-key")
	path := filepath.Join(testutil.CanonicalTempDir(t), "config.yaml")
	raw := `default_model: first
model_providers:
  - id: relay
    name: Relay
    provider: openai
    api: responses
    base_url: https://one.test/custom/v1/responses
    api_key: $SHARED_MODEL_FIXTURE
  - id: alternate
    name: Alternate
    provider: openai
    base_url: https://two.test/native/chat/completions
    api_key: second-key
models:
  - name: first
    display_name: Shared
    provider_id: relay
    model: claude-via-gateway
  - name: second
    display_name: Shared
    provider_id: alternate
    model: claude-via-gateway
`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	limits := harness.DefaultBudgetLimits()
	cfg := deerflow.Config{Budget: &limits}
	connections := 1
	_, err := ApplyConfig(path, &cfg, &connections, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.APIKey != "fixture-key" || cfg.BaseURL != "https://one.test/custom/v1" || cfg.API != harness.ModelAPIResponses || cfg.Model != "claude-via-gateway" {
		t.Fatal("default model did not inherit its provider")
	}
	route := cfg.ModelRoutes["deerflow-config:second"]
	if route.Provider != "openai" || route.BaseURL != "https://two.test/native" || route.APIKey != "second-key" || route.Model != cfg.Model {
		t.Fatal("duplicate upstream ID routed incorrectly")
	}
	if len(cfg.Models) != 2 || cfg.Models[0].Name != "Relay / Shared" || cfg.Models[1].Name != "Alternate / Shared" {
		t.Fatal("model picker must identify each supplier")
	}
	for i, want := range []harness.ModelSupplier{{ID: "relay", Name: "Relay"}, {ID: "alternate", Name: "Alternate"}} {
		if got := cfg.Models[i].Supplier; got == nil || *got != want {
			t.Fatalf("supplier for %q = %+v, want %+v", cfg.Models[i].Value, got, want)
		}
	}
	t.Setenv("OPENAI_API_KEY", "unrelated-key")
	cfg.APIKey = ""
	ApplyModelKeyFallback(&cfg)
	if cfg.APIKey != "" {
		t.Fatal("cleared provider key picked up an unrelated environment credential")
	}
}
