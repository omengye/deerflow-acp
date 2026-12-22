package deerflow

import (
	"path/filepath"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/websearch"
)

func TestTeamWebProviderPreflight(t *testing.T) {
	for _, tc := range []struct {
		name, search, fetch string
		deny                bool
		configured          bool
	}{
		{"unconfigured", "provider_not_configured", "ready", false, false},
		{"configured", "ready", "ready", false, true},
		{"disabled", "disabled", "ready", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tools := []harness.BuiltinToolConfig{{Name: "web_search"}, {Name: "web_fetch"}}
			seed := harness.SearchConfig{DefaultProvider: "brave", FetchProvider: "local", Providers: map[string]harness.SearchProviderConfig{}}
			if tc.configured {
				seed.Providers["brave"] = harness.SearchProviderConfig{APIKey: "fixture-secret"}
			}
			manager, err := websearch.New(filepath.Join(t.TempDir(), "providers.json"), websearch.Seed(seed, tools, ""), harness.NetworkConfig{})
			if err != nil {
				t.Fatal(err)
			}
			cfg := Config{search: manager, BuiltinTools: tools}
			if tc.deny {
				cfg.ToolPolicy.Denylist = []string{"web_search"}
			}
			got := teamWebStatus(cfg)
			if len(got) != 2 || got["web_search"] != tc.search || got["web_fetch"] != tc.fetch {
				t.Fatal(got)
			}
			status, err := manager.Status()
			if err != nil || len(status.AwaitingConfiguration) > 0 {
				t.Fatalf("probe requested configuration: %v", err)
			}
		})
	}
}
