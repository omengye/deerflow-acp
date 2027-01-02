package provider

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/tidwall/gjson"
	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

func TestPromptCacheCanonicalToolsAnd400Fallback(t *testing.T) {
	var calls atomic.Int32
	var sawCacheControl, sawFallbackWithoutCache, sawSortedTools atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		n := calls.Add(1)
		tools := gjson.GetBytes(body, "tools").Array()
		if len(tools) == 2 &&
			tools[0].Get("function.name").String() == "alpha" &&
			tools[1].Get("function.name").String() == "zebra" &&
			tools[0].Get("function.parameters.required.0").String() == "a" &&
			tools[0].Get("function.parameters.required.1").String() == "b" {
			sawSortedTools.Store(true)
		}
		cc := gjson.GetBytes(body, "messages.0.content.0.cache_control.type").String()
		if n == 1 {
			if cc == "ephemeral" {
				sawCacheControl.Store(true)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":{"code":"unsupported_parameter","param":"cache_control","message":"cache_control is not supported"}}`)
			return
		}
		if cc == "" {
			sawFallbackWithoutCache.Store(true)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: "+`{"id":"c1","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`+"\n\n")
		fmt.Fprint(w, "data: "+`{"id":"c1","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}`+"\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	endpoint := srv.URL + "/v1"
	t.Setenv("DEERFLOW_MODEL_CACHE_CONTROL_ENDPOINTS", endpoint)

	llm, err := newThinLLM(llmSpec{
		modelName: "test-cache-model",
		baseURL:   endpoint,
	})
	if err != nil {
		t.Fatal(err)
	}
	req := &model.LLMRequest{
		Config: &genai.GenerateContentConfig{
			SystemInstruction: genai.NewContentFromText("You are helpful.", genai.RoleUser),
			Tools: []*genai.Tool{{
				FunctionDeclarations: []*genai.FunctionDeclaration{
					{Name: "zebra", Description: "z", ParametersJsonSchema: map[string]any{"type": "object"}},
					{Name: "alpha", Description: "a", ParametersJsonSchema: map[string]any{
						"type": "object", "required": []any{"b", "a"},
						"properties": map[string]any{"a": map[string]any{"type": "string"}, "b": map[string]any{"type": "string"}},
					}},
				},
			}},
		},
		Contents: []*genai.Content{genai.NewContentFromText("hi", genai.RoleUser)},
	}
	var got string
	for resp, err := range llm.GenerateContent(t.Context(), req, true) {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resp != nil && !resp.Partial && resp.Content != nil {
			for _, p := range resp.Content.Parts {
				got += p.Text
			}
		}
	}
	if got != "ok" || calls.Load() != 2 || !sawCacheControl.Load() || !sawFallbackWithoutCache.Load() || !sawSortedTools.Load() {
		t.Fatalf("got=%q calls=%d cc=%t fallback=%t sorted=%t", got, calls.Load(), sawCacheControl.Load(), sawFallbackWithoutCache.Load(), sawSortedTools.Load())
	}
}

func TestStreamRepeatsDetectsLoops(t *testing.T) {
	var r streamRepeats
	chunk := strings.Repeat("looping thought ", 64)
	var err error
	for range 16 {
		err = r.reason(chunk)
		if err != nil {
			break
		}
	}
	if err != harness.StopReasoningLoop {
		t.Fatalf("expected StopReasoningLoop, got %v", err)
	}

	var r2 streamRepeats
	argChunk := strings.Repeat(`"x":1,`, 512)
	for range 16 {
		err = r2.tool(0, "call-1", argChunk)
		if err != nil {
			break
		}
	}
	if err != harness.StopToolInputLoop {
		t.Fatalf("expected StopToolInputLoop, got %v", err)
	}
}

func TestParseRetryAfterAndEmptySSEPrimingRetry(t *testing.T) {
	h := http.Header{}
	h.Set("Retry-After-Ms", "1500")
	if got := parseRetryAfter(h); got != 1500*time.Millisecond {
		t.Fatalf("Retry-After-Ms got %v", got)
	}
	h = http.Header{}
	h.Set("Retry-After", "4")
	if got := parseRetryAfter(h); got != 4*time.Second {
		t.Fatalf("Retry-After seconds got %v", got)
	}
	h.Set("Retry-After", "999")
	if got := parseRetryAfter(h); got != maxRetryAfterDelay {
		t.Fatalf("Retry-After clamp got %v", got)
	}

	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if attempts.Add(1) == 1 {
			// Empty 200 SSE priming drop: 0 frames before EOF.
			w.WriteHeader(http.StatusOK)
			return
		}
		fmt.Fprint(w, "data: "+`{"id":"c2","choices":[{"index":0,"delta":{"role":"assistant","content":"recovered"},"finish_reason":"stop"}]}`+"\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	llm, err := newThinLLM(llmSpec{modelName: "m", baseURL: srv.URL + "/v1"})
	if err != nil {
		t.Fatal(err)
	}
	var text string
	for resp, err := range llm.GenerateContent(t.Context(), &model.LLMRequest{Contents: []*genai.Content{genai.NewContentFromText("hi", genai.RoleUser)}}, true) {
		if err != nil {
			t.Fatalf("expected empty SSE priming retry to succeed, got %v", err)
		}
		if resp != nil && !resp.Partial && resp.Content != nil {
			for _, p := range resp.Content.Parts {
				text += p.Text
			}
		}
	}
	if text != "recovered" || attempts.Load() != 2 {
		t.Fatalf("text=%q attempts=%d", text, attempts.Load())
	}
}

func TestResponsesImageGenerationToolAndDecode(t *testing.T) {
	pngBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 1, 2, 3, 4}
	b64 := base64.StdEncoding.EncodeToString(pngBytes)
	var sawImageTool atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		for _, tool := range gjson.GetBytes(body, "tools").Array() {
			if tool.Get("type").String() == "image_generation" {
				sawImageTool.Store(true)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		resp := map[string]any{
			"id":     "resp_1",
			"status": "completed",
			"output": []any{
				map[string]any{
					"id":            "ig_1",
					"type":          "image_generation_call",
					"status":        "completed",
					"output_format": "png",
					"result":        b64,
				},
				map[string]any{
					"id":   "msg_1",
					"type": "message",
					"role": "assistant",
					"content": []any{
						map[string]any{"type": "output_text", "text": "Here is your image."},
					},
				},
			},
			"usage": map[string]any{"input_tokens": 10, "output_tokens": 5, "total_tokens": 15},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	llm, err := newThinLLM(llmSpec{
		modelName: "gpt-4o",
		baseURL:   srv.URL + "/v1",
		responses: true,
		metrics:   &Metrics{ImageGeneration: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	var gotImage []byte
	var gotMIME, gotText string
	for resp, err := range llm.GenerateContent(t.Context(), &model.LLMRequest{Contents: []*genai.Content{genai.NewContentFromText("draw a cat", genai.RoleUser)}}, false) {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resp != nil && resp.Content != nil {
			for _, p := range resp.Content.Parts {
				if p.InlineData != nil {
					gotImage = p.InlineData.Data
					gotMIME = p.InlineData.MIMEType
				} else if p.Text != "" {
					gotText += p.Text
				}
			}
		}
	}
	if !sawImageTool.Load() || gotMIME != "image/png" || string(gotImage) != string(pngBytes) || gotText != "Here is your image." {
		t.Fatalf("sawTool=%t mime=%q imgLen=%d text=%q", sawImageTool.Load(), gotMIME, len(gotImage), gotText)
	}

	// Verify explicit 0% cache hit ratio reporting in Observation.Finish.
	var obs Observation
	obs.started = time.Now().Add(-5 * time.Millisecond)
	obs.attempt = 1
	evs := obs.Finish(&Metrics{Model: "m"}, budget.Reservation{}, harness.Usage{InputTokens: 100, OutputTokens: 20, TotalTokens: 120, CachedTokens: 0}, nil, nil)
	if len(evs) != 1 || evs[0].Timing == nil || evs[0].Timing.CacheHitRatio == nil || *evs[0].Timing.CacheHitRatio != 0 || evs[0].Timing.CachedTokens == nil || *evs[0].Timing.CachedTokens != 0 {
		t.Fatalf("expected explicit 0%% cache metrics, got %+v", evs)
	}
	_ = errors.New
}
