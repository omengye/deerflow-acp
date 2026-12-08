package desktopconfig

import (
	"os"
	"testing"

	deerflow "github.com/omengye/deerflow-acp/go-harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/configschema"
	"github.com/omengye/deerflow-acp/go-harness/internal/launch"
)

func TestModelOutputSettingsRoundTripAndRejectInvalidSave(t *testing.T) {
	options := setup(t)
	_ = run(t, options, "snapshot", nil)
	old, err := readYAML(options.Config)
	if err != nil {
		t.Fatal(err)
	}
	object(old, "local_acp")["max_output_tokens"] = 4096
	if err := writeYAMLAtomic(options.Config, old); err != nil {
		t.Fatal(err)
	}
	doc := run(t, options, "snapshot", nil)
	if _, present := readObject(doc, "runtime")["max_output_tokens"]; present {
		t.Fatal("retired host cap was exposed in the settings draft")
	}
	first := modelByName(t, doc, "first")
	first["max_output_tokens"], first["max_supported_output_tokens"] = 16384, 64000
	doc["runtime"].(map[string]any)["max_output_tokens"] = 16384
	saved := run(t, options, "save", doc)
	disk, err := readYAML(options.Config)
	if err != nil {
		t.Fatal(err)
	}
	if _, present := readObject(disk, "local_acp")["max_output_tokens"]; present {
		t.Fatal("old draft or native config restored the retired host cap")
	}
	var cfg deerflow.Config
	if _, err := launch.ApplyConfig(options.Config, &cfg, new(int), nil); err != nil {
		t.Fatal(err)
	}
	if got := cfg.ModelOutputLimits[cfg.Model]; got.MaxOutputTokens != 16384 || got.MaxSupportedOutputTokens != 64000 {
		t.Fatalf("limits not loaded: %+v", got)
	}
	delete(modelByName(t, saved, "first"), "max_output_tokens")
	delete(modelByName(t, saved, "first"), "max_supported_output_tokens")
	saved = run(t, options, "save", saved)
	if got := modelByName(t, saved, "first"); !configschema.SameValue(got["max_output_tokens"], 16384) || !configschema.SameValue(got["max_supported_output_tokens"], 64000) {
		t.Fatalf("old draft erased limits: output=%v service=%v", got["max_output_tokens"], got["max_supported_output_tokens"])
	}
	before, err := os.ReadFile(options.Config)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ output, supported any }{
		{16384, 8192}, {-1, 64000}, {1.5, 64000}, {"16384", 64000}, {nil, 64000}, {4096, -1},
	} {
		first := modelByName(t, saved, "first")
		first["max_output_tokens"], first["max_supported_output_tokens"] = tc.output, tc.supported
		for _, operation := range []string{"validate", "save"} {
			if _, err := Run(options, operation, mustJSON(t, saved)); err == nil {
				t.Fatalf("%s accepted invalid limits: %+v", operation, tc)
			}
		}
	}
	after, err := os.ReadFile(options.Config)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("rejected save modified config")
	}
}
