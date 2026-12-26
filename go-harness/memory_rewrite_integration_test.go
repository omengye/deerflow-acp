package deerflow

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestAuxiliaryWorkerFollowsCatalogReloadAndClear(t *testing.T) {
	t.Setenv("DEERFLOW_TOOL_MODEL", "")
	t.Setenv("DEERFLOW_MEMORY_MODEL", "")
	ctx := t.Context()
	c, _, cfg := memoryStage0ConfiguredClient(t, Config{MemorySingleUser: true, MemoryExtraction: true}, func(w http.ResponseWriter, r *http.Request) {
		t.Error("model selection must not probe a provider")
	})
	digest := func() string {
		t.Helper()
		req, err := c.memoryExtractor.Load().Prepare("extract", "same facts")
		if err != nil {
			t.Fatal(err)
		}
		return req.Digest
	}
	main := digest()
	cfg.AuxiliaryModel = "small"
	cfg.ModelRoutes = map[string]harness.ModelRoute{"small": {Provider: cfg.Provider, APIKey: cfg.APIKey, Model: "aux-wire", BaseURL: cfg.BaseURL}}
	if err := c.ReloadModels(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	aux := digest()
	if main == aux {
		t.Fatal("worker still uses primary after switching to auxiliary")
	}
	cfg.AuxiliaryModel = ""
	if err := c.ReloadModels(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if digest() != main {
		t.Fatal("worker kept using previously selected provider")
	}
}

func TestMemoryQueryRewriteIntegrated(t *testing.T) {
	t.Setenv("DEERFLOW_MEMORY_QUERY_REWRITE", "")
	t.Setenv("DEERFLOW_MEMORY_MODEL", "")
	t.Setenv("DEERFLOW_TOOL_MODEL", "")
	for _, mode := range []string{"match", "timeout", "empty", "exact", "no_aux", "same", "off", "legacy", "clear", "reload"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			var aux, main atomic.Int32
			var recalled, leaked atomic.Bool
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Model    string
					Messages []struct {
						Role    string
						Content json.RawMessage
					}
					Tools []json.RawMessage
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
					return
				}
				answer := "done"
				if request.Model == "rewrite-wire" {
					aux.Add(1)
					if len(request.Tools) > 0 {
						leaked.Store(true)
					}
					if mode == "timeout" {
						select {
						case <-r.Context().Done():
						case <-time.After(4 * time.Second):
							t.Error("rewrite was not cancelled")
						}
						return
					}
					answer = "orchid"
				} else {
					main.Add(1)
					for _, msg := range request.Messages {
						if msg.Role == "system" && strings.Contains(string(msg.Content), "favorite flower is orchid") {
							recalled.Store(true)
						}
						if msg.Role == "user" && strings.Contains(string(msg.Content), "orchid") {
							leaked.Store(true)
						}
					}
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "data: {\"id\":\"fixture\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":%q},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":50,\"completion_tokens\":1,\"total_tokens\":51}}\n\ndata: [DONE]\n\n", answer)
			}))
			defer provider.Close()
			cfg := Config{DataDir: t.TempDir(), Provider: "openai", Model: "main", APIKey: "fixture", BaseURL: provider.URL + "/v1", AuxiliaryModel: "rewrite", ModelRoutes: map[string]harness.ModelRoute{"rewrite": {Provider: "openai", BaseURL: provider.URL + "/v1", Model: "rewrite-wire", APIKey: "fixture"}}}
			switch mode {
			case "no_aux", "reload":
				cfg.AuxiliaryModel = ""
			case "same":
				cfg.AuxiliaryModel = "main"
			case "off":
				t.Setenv("DEERFLOW_MEMORY_QUERY_REWRITE", "0")
			case "legacy":
				cfg.AuxiliaryModel = ""
				t.Setenv("DEERFLOW_MEMORY_MODEL", "rewrite")
			}
			client, err := Open(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			if mode == "clear" || mode == "reload" {
				cfg.AuxiliaryModel = ""
				if mode == "reload" {
					cfg.AuxiliaryModel = "rewrite"
				}
				if err := client.ReloadModels(ctx, cfg); err != nil {
					t.Fatal(err)
				}
			}
			session, err := client.NewSession(ctx, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			query := "上次提到的植物是什么"
			if mode == "exact" {
				query = "config.json"
			}
			if mode != "empty" {
				if _, err = client.CreateMemoryFact(ctx, session.ID, harness.MemoryWorkspace, harness.MemoryCandidate{Content: "favorite flower is orchid", Category: "preference", Confidence: 1}); err != nil {
					t.Fatal(err)
				}
			}
			start := time.Now()
			result, err := client.Run(ctx, session.ID, []harness.Content{{Type: "text", Text: query}}, nil, nil)
			if err != nil || result.StopReason != "end_turn" || main.Load() != 1 || leaked.Load() {
				t.Fatalf("run=%+v err=%v main=%d leaked=%v", result, err, main.Load(), leaked.Load())
			}
			want := int32(1)
			if mode != "match" && mode != "timeout" && mode != "legacy" && mode != "reload" {
				want = 0
			}
			if aux.Load() != want || recalled.Load() != (want == 1 && mode != "timeout") {
				t.Fatalf("aux=%d want=%d recalled=%v elapsed=%v", aux.Load(), want, recalled.Load(), time.Since(start))
			}
		})
	}
}
