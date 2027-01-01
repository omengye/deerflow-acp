package eino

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
