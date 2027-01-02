package host

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/provider"
	"github.com/omengye/deerflow-acp/go-harness/internal/modelstreamtest"
	"google.golang.org/genai"
)

func TestMemoryExtractorADKTextOnly(t *testing.T) {
	server := httptest.NewServer(modelstreamtest.RequireStreaming(t, func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Messages []struct{ Role, Content string }
			Tools    []any
			Limit    int `json:"max_completion_tokens"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Error(err)
			return
		}
		if len(in.Messages) != 2 || in.Messages[0].Content != "extract" || in.Messages[1].Content != "fixture" || len(in.Tools) != 0 || in.Limit != 123 {
			t.Error("unexpected memory request or budget")
		}
		_ = modelstreamtest.WriteCompletion(w, map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "{}"}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
		})
	}))
	defer server.Close()
	e, err := NewMemoryExtractor(t.Context(), Config{Provider: "openai", Model: "fixture", BaseURL: server.URL, APIKey: "fixture-only"})
	if err != nil {
		t.Fatal(err)
	}
	request, err := e.Prepare("extract", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	got := e.Stream(t.Context(), request, 123)
	if !got.Complete || got.ErrorCode != "" || got.Raw != "{}" || got.Usage.TotalTokens != 15 {
		t.Fatalf("memory response: %+v", got)
	}
}

func TestMemoryStage3ExtractorRequiresTerminalUsage(t *testing.T) {
	content := func(text string) provider.TextResult { return provider.TextResult{Text: text} }
	usage := func(finish genai.FinishReason, input, output int64) provider.TextResult {
		return provider.TextResult{Finish: finish, Usage: &harness.Usage{InputTokens: input, OutputTokens: output, TotalTokens: input + output}}
	}
	stop := provider.TextResult{Finish: genai.FinishReasonStop}
	for _, tc := range []struct {
		name     string
		parts    []provider.TextResult
		complete bool
		reason   string
		tokens   int64
	}{
		{"usage_tail", []provider.TextResult{content("{}"), stop, usage("", 10, 5)}, true, "", 15},
		{"usage_with_finish", []provider.TextResult{content("{}"), usage(genai.FinishReasonStop, 10, 5)}, true, "", 15},
		{"early_usage_without_finish", []provider.TextResult{usage("", 10, 0), content("{}")}, false, "stream_incomplete", 10},
		{"early_usage_without_tail", []provider.TextResult{usage("", 10, 0), content("{}"), stop}, false, "usage_missing", 10},
		{"missing_usage", []provider.TextResult{content("{}"), stop}, false, "usage_missing", 0},
		{"oversize_still_reads_usage", []provider.TextResult{content(strings.Repeat("x", 16385)), usage(genai.FinishReasonMaxTokens, 10, 100)}, true, "response_too_large", 110},
		{"invalid_usage", []provider.TextResult{content("{}"), usage(genai.FinishReasonStop, -1, 2)}, false, "invalid_usage", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &MemoryExtractor{identity: "fixture"}
			req, err := e.Prepare("extract", "我在北京")
			if err != nil {
				t.Fatal(err)
			}
			other, err := e.Prepare("extract", "我在上海")
			if err != nil {
				t.Fatal(err)
			}
			if req.Digest == other.Digest || req.InputTokens <= 0 {
				t.Fatal("request is not content-bound")
			}
			wire := []byte(`[{"role":"system","content":"extract"},{"role":"user","content":"我在北京"}]`)
			want := fmt.Sprintf("%x", sha256.Sum256(append([]byte("fixture\x00"), wire...)))
			if req.Digest != want || req.InputTokens != budget.EstimatedTextTokens(wire)+budget.EstimatedTextTokens([]byte("null"))+16 {
				t.Fatal("queued job identity or reservation changed")
			}
			var output memoryOutput
			for _, part := range tc.parts {
				output.observe(part)
			}
			got := output.finish()
			if got.Complete != tc.complete || got.ErrorCode != tc.reason || got.Usage.TotalTokens != tc.tokens || len(got.Raw) > 16384 {
				t.Fatalf("%+v", got)
			}
		})
	}
}

func TestMemoryExtractorAuxiliaryRouteModelFallback(t *testing.T) {
	var seenModel string
	server := httptest.NewServer(modelstreamtest.RequireStreaming(t, func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Model string }
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Error(err)
			return
		}
		seenModel = in.Model
		_ = modelstreamtest.WriteCompletion(w, map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "{}"}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 5, "completion_tokens": 2, "total_tokens": 7},
		})
	}))
	defer server.Close()
	cfg := Config{
		Provider:       "openai",
		Model:          "main-model",
		BaseURL:        server.URL,
		APIKey:         "fixture",
		AuxiliaryModel: "aux-mem",
		ModelRoutes: map[string]harness.ModelRoute{
			"aux-mem": {Provider: "openai", BaseURL: server.URL, APIKey: "fixture"}, // Model intentionally empty
		},
	}
	e, err := NewMemoryExtractor(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	req, err := e.Prepare("extract", "hello")
	if err != nil {
		t.Fatal(err)
	}
	got := e.Stream(t.Context(), req, 64)
	if !got.Complete || seenModel != "aux-mem" {
		t.Fatalf("expected fallback model aux-mem, got model=%q resp=%+v", seenModel, got)
	}
}
