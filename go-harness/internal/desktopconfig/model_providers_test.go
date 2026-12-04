package desktopconfig

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/internal/modelstreamtest"
)

func TestSharedProviderSaveRotationAndEndpointChange(t *testing.T) {
	options := setup(t)
	doc := run(t, options, "snapshot", nil)
	const key = "fixture-shared-private-key"
	doc["model_providers"] = []any{map[string]any{"id": "gateway", "name": "Gateway", "provider": "openai", "api": "responses", "base_url": "https://example.test/v1/responses", "api_key": key, "catalog": "openai"}}
	for _, row := range list(doc, "models") {
		m := row.(map[string]any)
		m["provider_id"] = "gateway"
		m["catalog_model"] = "canonical"
		m["metadata_sources"] = map[string]any{"context_window": "models.dev"}
	}
	doc = run(t, options, "save", doc)
	encoded, _ := json.Marshal(doc)
	if strings.Contains(string(encoded), key) {
		t.Fatal("secret reached the settings snapshot")
	}
	raw, err := os.ReadFile(options.Config)
	if err != nil || strings.Count(string(raw), key) != 1 || strings.Contains(string(raw), "first-private-key") {
		t.Fatal("shared key must be stored once")
	}
	for _, row := range list(doc, "models") {
		m := row.(map[string]any)
		if m["api_key"] != "" || m["provider_id"] != "gateway" || m["api"] != "responses" || m["base_url"] != "https://example.test/v1" || m["catalog_model"] != "canonical" {
			t.Fatal("inherited projection is incomplete")
		}
	}
	p := list(doc, "model_providers")[0].(map[string]any)
	if p["api_key_configured"] != true || p["api_key"] != "" {
		t.Fatal("saved credentials must be write-only")
	}
	p["api_key"] = "rotated-fixture"
	doc = run(t, options, "save", doc)
	p = list(doc, "model_providers")[0].(map[string]any)
	unchanged, err := mergeModelProviderDraft(p, []any{map[string]any{"id": "gateway", "name": "Gateway", "provider": "openai", "base_url": p["base_url"], "api_key": "rotated-fixture"}})
	if err != nil || unchanged["api_key"] != "rotated-fixture" {
		t.Fatal("an unchanged draft should test with its saved credential")
	}
	p["base_url"] = "https://elsewhere.test/v1"
	doc = run(t, options, "save", doc)
	if list(doc, "model_providers")[0].(map[string]any)["api_key_configured"] != false {
		t.Fatal("credential transferred to a different endpoint")
	}
	doc["model_providers"] = []any{}
	data, _ := json.Marshal(doc)
	if _, err := Run(options, "save", data); err == nil {
		t.Fatal("deleted referenced provider")
	}
}

func TestLinkedModelProbeUsesItsDraftConnection(t *testing.T) {
	options := setup(t)
	doc := run(t, options, "snapshot", nil)
	model := modelByName(t, doc, "first")
	model["provider_id"] = "custom"
	t.Setenv("OPENAI_API_KEY", "unrelated-openai")
	for _, tc := range []struct{ family, api, key, suffix string }{
		{"openai", "chat_completions", "draft-key", "/v1/chat/completions"},
		{"openai", "responses", "", "/v1/responses"},
	} {
		t.Run(tc.family+"/"+tc.api, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.URL.Path != "/relay"+tc.suffix {
					t.Errorf("incorrect model route %s", r.URL.Path)
				}
				got := r.Header.Get("Authorization")
				if tc.key == "" {
					if got != "" || r.Header.Get("X-Api-Key") != "" {
						t.Error("ambient credentials attached to a keyless model")
					}
					w.WriteHeader(http.StatusForbidden)
					return
				}
				if got != "Bearer "+tc.key {
					t.Error("model probe ignored the draft key")
				}
				_ = modelstreamtest.WriteCompletion(w, map[string]any{"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "OK"}, "finish_reason": "stop"}}})
			}))
			defer srv.Close()
			provider := map[string]any{"id": "custom", "name": "Custom", "provider": tc.family, "api": tc.api, "api_key": tc.key, "base_url": srv.URL + "/relay" + tc.suffix}
			result := run(t, options, "test-model", map[string]any{"model": model, "provider": provider})
			if calls.Load() != 1 || tc.key != "" && result["ok"] != true {
				t.Fatalf("probe: %v (%d calls)", result, calls.Load())
			}
		})
	}
}
