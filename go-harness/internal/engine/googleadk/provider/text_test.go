package provider

import (
	"errors"
	"fmt"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/tidwall/gjson"
	"google.golang.org/genai"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestTextIsolatedADK(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "ambient")
	for _, api := range []harness.ModelAPI{harness.ModelAPIChatCompletions, harness.ModelAPIResponses} {
		t.Run(string(api), func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				req := gjson.ParseBytes(body)
				storeOK := !req.Get("store").Exists()
				if api == harness.ModelAPIResponses {
					storeOK = req.Get("store").Raw == "false"
				}
				if !req.Get("stream").Bool() || !storeOK || req.Get("tools").Exists() || r.Header.Get("Authorization") != "" || !strings.Contains(req.Raw, "instruction") || !strings.Contains(req.Raw, "payload") {
					t.Error("expected isolated model request")
				}
				w.Header().Set("Content-Type", "text/event-stream")
				if api == harness.ModelAPIChatCompletions {
					if req.Get("messages.#").Int() != 2 || req.Get("max_tokens").Int() != 128 || req.Get("max_completion_tokens").Exists() || req.Get("response_format.type").String() != "json_schema" {
						t.Error("Chat request lost schema or output cap")
					}
					fmt.Fprint(w, "data: "+`{"id":"chat","choices":[{"index":0,"delta":{"content":"{}"},"finish_reason":"stop"}]}`+"\n\n")
					fmt.Fprint(w, "data: "+`{"id":"chat","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`+"\n\ndata: [DONE]\n\n")
				} else {
					if req.Get("max_output_tokens").Int() != 128 || req.Get("text.format.type").String() != "json_schema" {
						t.Error("Responses request lost schema or output cap")
					}
					fmt.Fprint(w, "data: "+`{"type":"response.reasoning_summary_text.delta","delta":"private"}`+"\n\n")
					fmt.Fprint(w, "data: "+`{"type":"response.completed","response":{"id":"r","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"{}"}]}],"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}}`+"\n\n")
				}
			}))
			defer server.Close()
			route := harness.ModelRoute{API: api, Model: "test", BaseURL: server.URL + "/v1"}
			if api == harness.ModelAPIChatCompletions {
				route.OutputTokenParameter = harness.OutputTokensLegacy
			}
			text, err := NewText(t.Context(), route)
			if err != nil {
				t.Fatal(err)
			}
			got, err := text.Generate(t.Context(), TextRequest{System: "instruction", User: "payload", MaxOutputTokens: 128, JSONSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}})
			if err != nil || got.Text != "{}" || got.Finish != genai.FinishReasonStop || got.Usage == nil || got.Usage.TotalTokens != 15 || calls.Load() != 1 {
				t.Fatalf("result=%+v calls=%d error=%v", got, calls.Load(), err)
			}
		})
	}
}

func TestTextRejectsToolsAndUnfinishedStreams(t *testing.T) {
	for _, tc := range []struct {
		name, frame string
		want        error
	}{
		{"tool", `{"id":"chat","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call","type":"function","function":{"name":"lookup","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`, ErrInvalidToolCall},
		{"unfinished", `{"id":"chat","choices":[{"index":0,"delta":{"content":"{}"}}]}`, ErrMissingTerminal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: "+tc.frame+"\n\ndata: [DONE]\n\n")
			}))
			defer server.Close()
			llm, err := NewText(t.Context(), harness.ModelRoute{Model: "test", BaseURL: server.URL + "/v1"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := llm.Generate(t.Context(), TextRequest{User: "payload", MaxOutputTokens: 128}); !errors.Is(err, tc.want) || calls.Load() != 1 {
				t.Fatalf("calls=%d error=%v", calls.Load(), err)
			}
		})
	}
}
