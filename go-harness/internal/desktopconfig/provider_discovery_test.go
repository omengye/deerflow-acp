package desktopconfig

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

func TestDiscoveryIgnoresAmbiguousTokenLimits(t *testing.T) {
	raw := map[string]any{"max_input_tokens": 200000.0, "max_tokens": 8192.0}
	if len(discoveredModel("gateway-id", raw)) != 1 {
		t.Fatal("ambiguous max_tokens was treated as an OpenAI model capability")
	}
}

func TestDiscoveryExtractsExplicitReasoningEfforts(t *testing.T) {
	raw := map[string]any{
		"reasoning_efforts": []any{"max", "high", "high", true, "unsupported"},
		"reasoning_options": []any{
			map[string]any{"type": "effort", "values": []any{"xhigh", "max", "medium"}},
			map[string]any{"type": "budget", "values": []any{"low"}},
			map[string]any{"type": "effort", "values": "low"},
		},
	}
	got := discoveredModel("model-id", raw)["reasoning_efforts"]
	if !reflect.DeepEqual(got, []string{"max", "high", "xhigh", "medium"}) {
		t.Fatalf("discovered efforts = %#v", got)
	}
	for _, row := range []map[string]any{
		{"reasoning": true, "reasoning_efforts": true},
		{"reasoning_efforts": []any{false}, "reasoning_options": []any{map[string]any{"type": "effort", "values": "high"}}},
	} {
		if _, ok := discoveredModel("model-id", row)["reasoning_efforts"]; ok {
			t.Fatalf("inferred reasoning efforts from %#v", row)
		}
	}
	for _, row := range []map[string]any{
		{"reasoning_efforts": []any{}},
		{"reasoning_efforts": []any{"none", "minimal"}},
		{"reasoning_options": []any{map[string]any{"type": "effort", "values": []any{}}}},
		{"reasoning_options": []any{map[string]any{"type": "effort", "values": []any{"unavailable"}}}},
	} {
		got := discoveredModel("model-id", row)["reasoning_efforts"]
		if !reflect.DeepEqual(got, []string{}) {
			t.Fatalf("explicit unsupported or empty list %#v yielded %#v", row, got)
		}
	}
}

func TestListProviderModelsFromDraft(t *testing.T) {
	for _, tc := range []struct{ protocol, api, base, path, cursor string }{
		{"openai", "chat_completions", "/relay/v1/chat/completions", "/relay/v1/models", "after"},
		{"openai", "responses", "/relay/v1/responses", "/relay/v1/models", "after"},
	} {
		t.Run(tc.protocol+"-"+tc.api, func(t *testing.T) {
			options := setup(t)
			doc := run(t, options, "snapshot", nil)
			t.Setenv("DEERFLOW_DISCOVERY_KEY", "test-provider-secret")
			var calls atomic.Int32
			// The fake proxy is the only way to reach this .invalid host.
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Method != "GET" || r.URL.Host != "discovery.invalid" || r.URL.Path != tc.path {
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
				}
				if r.Header.Get("Authorization") != "Bearer test-provider-secret" || r.Header.Get("x-api-key") != "" {
					t.Error("invalid OpenAI authentication")
				}
				switch r.URL.Query().Get(tc.cursor) {
				case "":
					fmt.Fprint(w, `{"data":[{"id":"a","name":"Alpha","context_length":64000,"top_provider":{"max_completion_tokens":8192}}],"has_more":true,"last_id":"a"}`)
				case "a":
					fmt.Fprint(w, `{"data":[{"id":"a"},{"id":"b","context_length":-1},{"id":""}]}`)
				default:
					t.Error("unexpected page cursor")
				}
			}))
			defer proxy.Close()
			networkProxy(doc)["enabled"], networkProxy(doc)["url"] = true, proxy.URL
			provider := map[string]any{"id": "test", "name": "Test", "provider": tc.protocol, "api": tc.api, "base_url": "http://discovery.invalid" + tc.base, "api_key": "$DEERFLOW_DISCOVERY_KEY"}
			before, err := os.ReadFile(options.Config)
			if err != nil {
				t.Fatal(err)
			}
			got := run(t, options, "list-provider-models", map[string]any{"provider": provider, "network": doc["network"]})
			want := []map[string]any{{"id": "a", "display_name": "Alpha", "context_window": 64000, "max_supported_output_tokens": 8192}, {"id": "b"}}
			if !reflect.DeepEqual(got["models"], want) || got["truncated"] != false || calls.Load() != 2 {
				t.Fatalf("unexpected discovery result %#v (requests %d)", got, calls.Load())
			}
			after, err := os.ReadFile(options.Config)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("discovery changed saved configuration")
			}
		})
	}
}

func TestListProviderModelsRejectsUnsafeRedirectAndSanitizesErrors(t *testing.T) {
	options := setup(t)
	run(t, options, "init", nil)
	second := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("followed a cross-origin redirect") }))
	defer second.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect/models":
			http.Redirect(w, r, second.URL, http.StatusTemporaryRedirect)
		case "/failure/models":
			http.Error(w, "test-private-key upstream private error", http.StatusUnauthorized)
		case "/cycle/models":
			fmt.Fprint(w, `{"data":[{"id":"a"}],"has_more":true,"last_id":"a"}`)
		default:
			fmt.Fprint(w, `{"unknown":"test-private-key"}`)
		}
	}))
	defer server.Close()
	for _, tc := range []struct{ path, fragment string }{{"redirect", "307"}, {"failure", "401"}, {"cycle", "分页"}, {"malformed", "模型列表"}} {
		provider := map[string]any{"id": "test", "name": "Test", "provider": "openai", "api": "auto", "base_url": server.URL + "/" + tc.path, "api_key": "test-private-key"}
		_, err := Run(options, "list-provider-models", mustJSON(t, map[string]any{"provider": provider}))
		if err == nil || !strings.Contains(err.Error(), tc.fragment) || strings.Contains(err.Error(), "test-private-key") || strings.Contains(err.Error(), server.URL) {
			t.Errorf("unexpected diagnostic for %s: %v", tc.path, err)
		}
	}
}

func TestListProviderModelsSavedKeyIsBoundToDestination(t *testing.T) {
	options := setup(t)
	run(t, options, "init", nil)
	headers := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers <- r.Header.Get("Authorization")
		fmt.Fprint(w, `{"data":[]}`)
	}))
	defer server.Close()
	saved, err := readYAML(options.Config)
	if err != nil {
		t.Fatal(err)
	}
	saved["model_providers"] = []any{map[string]any{"id": "relay", "name": "Relay", "provider": "openai", "api": "auto", "base_url": server.URL + "/v1", "api_key": "saved-demo-key"}}
	if err := writeYAMLAtomic(options.Config, saved); err != nil {
		t.Fatal(err)
	}
	draft := map[string]any{"id": "relay", "name": "Relay", "provider": "openai", "api": "auto", "api_key": "", "base_url": server.URL + "/v1"}
	request := map[string]any{"provider": draft}
	run(t, options, "list-provider-models", request)
	draft["clear_api_key"] = true
	run(t, options, "list-provider-models", request)
	draft["clear_api_key"], draft["base_url"] = false, server.URL+"/another-tenant/v1"
	run(t, options, "list-provider-models", request)
	for _, want := range []string{"Bearer saved-demo-key", "", ""} {
		if got := <-headers; got != want {
			t.Fatal("discovery used the wrong credential for the draft destination")
		}
	}
}
