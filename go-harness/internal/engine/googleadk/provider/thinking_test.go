package provider

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/tidwall/gjson"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/genai"
)

func TestModelWithTuning(t *testing.T) {
	for _, tc := range []struct {
		api                                         harness.ModelAPI
		parameter, mode, effort, wire, extra, value string
	}{
		{harness.ModelAPIAuto, "enable_thinking", "off", "high", "high", "enable_thinking", "false"},
		{harness.ModelAPIChatCompletions, "thinking_type", "on", "max", "max", "thinking.type", "enabled"},
		{harness.ModelAPIChatCompletions, "reasoning_effort", "off", "high", "none", "", ""},
		{harness.ModelAPIResponses, "reasoning_effort", "on", "xhigh", "xhigh", "", ""},
		{harness.ModelAPIResponses, "thinking_type", "off", "low", "low", "thinking.type", "disabled"},
		{harness.ModelAPIResponses, "", "default", "default", "", "", ""},
	} {
		t.Run(string(tc.api)+"/"+tc.parameter+"/"+tc.effort, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				field, limit := "reasoning_effort", "max_completion_tokens"
				if tc.api == harness.ModelAPIResponses {
					field, limit = "reasoning.effort", "max_output_tokens"
				}
				if got := gjson.GetBytes(data, field).String(); got != tc.wire {
					t.Errorf("%s=%q want %q", field, got, tc.wire)
				}
				if tc.extra != "" && gjson.GetBytes(data, tc.extra).String() != tc.value {
					t.Errorf("missing %s=%s", tc.extra, tc.value)
				}
				if gjson.GetBytes(data, limit).Int() != 115 {
					t.Error("thinking changed the reserved output allowance")
				}
				w.Header().Set("Content-Type", "text/event-stream")
				if tc.api == harness.ModelAPIResponses {
					fmt.Fprint(w, "data: "+`{"type":"response.completed","response":{"id":"r","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}}`+"\n\n")
				} else {
					fmt.Fprint(w, "data: "+`{"id":"x","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
				}
			}))
			defer server.Close()
			cfg := llmagent.Config{Name: "test", GenerateContentConfig: &genai.GenerateContentConfig{MaxOutputTokens: 115}}
			sess := harness.Session{ID: "s", Model: "alias", ThinkingMode: tc.mode, ReasoningEffort: tc.effort}
			err := ModelWithTuning(t.Context(), harness.ModelRoute{BaseURL: server.URL, Model: "wire", API: tc.api}, &cfg, sess, harness.ThinkingConfig{Parameter: tc.parameter}, []string{"low", "high", "xhigh", "max"})
			if err != nil {
				t.Fatal(err)
			}
			a, err := llmagent.New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			run, err := runner.NewInMemory("test", a)
			if err != nil {
				t.Fatal(err)
			}
			for _, err := range run.Run(t.Context(), "u", "s", genai.NewContentFromText("test", genai.RoleUser), agent.RunConfig{StreamingMode: agent.StreamingModeSSE, MaxLLMCalls: 1}) {
				if err != nil {
					t.Fatal(err)
				}
			}
		})
	}
	for _, sess := range []harness.Session{{ThinkingMode: "on"}, {ReasoningEffort: "max"}, {ThinkingMode: "other"}} {
		err := ModelWithTuning(t.Context(), harness.ModelRoute{Model: "test"}, &llmagent.Config{}, sess, harness.ThinkingConfig{Parameter: "reasoning_effort"}, []string{"low"})
		if !errors.Is(err, harness.ErrInvalidInput) {
			t.Fatalf("invalid selection %+v returned %v", sess, err)
		}
	}
}
