package provider

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

func TestMediaIsolation(t *testing.T) {
	assets := testAssets{"image": []byte("\x89PNG\r\n\x1a\nimage"), "audio": []byte("wav-data")}
	img := assets.content("image", "image/png")
	audio := assets.content("audio", "audio/wav")
	foreign := assets.content("image", "image/png")
	foreign.Asset.SessionID = "other"
	foreign.URI = harness.AssetURI(*foreign.Asset)
	corrupt := assets.content("image", "image/png")
	corrupt.Asset.SHA256 = strings.Repeat("0", 64)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); w.WriteHeader(400) }))
	defer server.Close()
	enabled := harness.MediaConfig{AudioModels: []string{"selected"}, VisionModels: []string{"selected"}}
	for _, tc := range []struct {
		name   string
		part   harness.Content
		policy harness.MediaConfig
		want   error
	}{
		{"foreign", foreign, enabled, harness.ErrPermissionDenied},
		{"disabled image", img, harness.MediaConfig{}, harness.ErrModelVisionUnavailable},
		{"disabled audio", audio, harness.MediaConfig{}, harness.ErrModelAudioUnavailable},
		{"responses audio", audio, enabled, harness.ErrModelAudioUnavailable},
		{"corrupt", corrupt, enabled, harness.ErrInvalidInput},
		{"inline", harness.Content{Type: "image", Data: "base64"}, enabled, harness.ErrInvalidInput},
		{"local file", harness.Content{Type: "file", URI: "file:///private"}, enabled, harness.ErrInvalidInput},
		{"remote image", harness.Content{Type: "file", URI: "https://example.invalid/a.png"}, enabled, harness.ErrInvalidInput},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := harness.ModelRoute{Model: "fixture", API: harness.ModelAPIResponses, BaseURL: server.URL}
			_, err := runModel(t, t.Context(), route, []harness.Content{tc.part}, assets, tc.policy)
			if !errors.Is(err, tc.want) {
				t.Errorf("error %v, want %v", err, tc.want)
			}
		})
	}
	if calls.Load() != 0 {
		t.Errorf("provider contacted %d times", calls.Load())
	}
}

func TestProxyPolicy(t *testing.T) {
	var calls atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Host != "model.invalid" || r.URL.Path != "/v1/chat/completions" {
			t.Error("unexpected target at local proxy")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: "+`{"id":"x","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	}))
	defer proxy.Close()
	route := harness.ModelRoute{Model: "test", BaseURL: "http://model.invalid/v1", Network: harness.NetworkConfig{Proxy: harness.ProxyConfig{URL: proxy.URL, Enabled: true}}}
	events, err := runModel(t, t.Context(), route, []harness.Content{{Text: "test"}}, nil, harness.MediaConfig{})
	if err != nil || calls.Load() != 1 || len(events) == 0 || events[0].Text != "ok" {
		t.Errorf("calls=%d events=%v err=%v", calls.Load(), events, err)
	}
}

func TestOutputFinalSuffixAndUsage(t *testing.T) {
	var out Output
	var text, reason strings.Builder
	var usage int
	consume := func(partial bool, content ...*genai.Part) {
		e := &session.Event{Author: "agent", LLMResponse: model.LLMResponse{Content: &genai.Content{Role: genai.RoleModel, Parts: content}, Partial: partial, UsageMetadata: &genai.GenerateContentResponseUsageMetadata{PromptTokenCount: 5, CandidatesTokenCount: 3, ThoughtsTokenCount: 2}}}
		events, err := out.Events(e)
		if err != nil {
			t.Fatal(err)
		}
		for _, event := range events {
			switch event.Kind {
			case "text_delta":
				text.WriteString(event.Text)
			case "reasoning_delta":
				reason.WriteString(event.Text)
			case "usage":
				usage++
				if event.Usage.TotalTokens != 10 || event.Usage.OutputTokens != 5 {
					t.Errorf("incorrect usage %+v", event.Usage)
				}
			default:
				t.Errorf("unexpected event %q", event.Kind)
			}
		}
	}
	consume(true, &genai.Part{Thought: true, Text: "thi"}, genai.NewPartFromText("答"))
	consume(false, &genai.Part{Thought: true, Text: "think"}, genai.NewPartFromText("答案"), &genai.Part{FunctionCall: &genai.FunctionCall{ID: "x", Name: "lookup"}})
	consume(false, genai.NewPartFromText("。"))
	if text.String() != "答案。" || reason.String() != "think" || usage != 2 {
		t.Errorf("text=%s reason=%s usage=%d", text.String(), reason.String(), usage)
	}
	if events, err := out.Events(&session.Event{Author: "user", LLMResponse: model.LLMResponse{Content: genai.NewContentFromText("private", genai.RoleUser)}}); len(events) > 0 || err != nil {
		t.Error("user event was treated as model output")
	}
	if _, err := out.Events(&session.Event{LLMResponse: model.LLMResponse{ErrorCode: "error", ErrorMessage: "secret"}}); !errors.Is(err, harness.ErrModelResponseInvalid) || strings.Contains(err.Error(), "secret") {
		t.Error("provider error was not sanitized")
	}
}

func TestToolArgumentIdentity(t *testing.T) {
	for _, raw := range []string{`{"path":"ok","Path":"changed"}`, `{"x":[{"nested":false,"nes\u0074ed":true}]}`, `{"a":1,"a":2}`, `null`, `[]`, `{"a":1}{}`} {
		if validObject(raw, true) || validObject(raw, false) {
			t.Errorf("accepted ambiguous input %s", raw)
		}
	}
	if validObject(`{"Path":"x"}`, false) || !validObject(`{"Path":"x"}`, true) || !validObject(`{"items":[{"item":true},{"item":false}]}`, false) {
		t.Error("case or nested object policy changed")
	}
}
