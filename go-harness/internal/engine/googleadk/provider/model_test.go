package provider

import (
	"bytes"
	"context"
	"crypto/sha256"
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
	"github.com/tidwall/gjson"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

type testAssets map[string][]byte

func (assets testAssets) Resolve(_ context.Context, sessionID string, ref harness.AssetRef) ([]byte, error) {
	if sessionID != "s" || ref.SessionID != sessionID {
		return nil, harness.ErrPermissionDenied
	}
	return assets[ref.ID], nil
}
func (assets testAssets) content(kind, mime string) harness.Content {
	raw := assets[kind]
	ref := harness.AssetRef{SessionID: "s", ID: kind, Name: "test", Kind: kind, MimeType: mime, SHA256: fmt.Sprintf("%x", sha256.Sum256(raw)), Size: int64(len(raw))}
	return harness.Content{Type: kind, Asset: &ref, URI: harness.AssetURI(ref), MimeType: mime}
}

func runModel(t *testing.T, ctx context.Context, route harness.ModelRoute, input []harness.Content, assets testAssets, policy harness.MediaConfig) ([]harness.RunEvent, error) {
	t.Helper()
	sess := harness.Session{ID: "s", Model: "selected"}
	msg, err := Input(ctx, harness.RunRequest{Session: sess, Input: input}, assets)
	if err != nil {
		return nil, err
	}
	cfg := llmagent.Config{Name: "test", GenerateContentConfig: &genai.GenerateContentConfig{MaxOutputTokens: 128}}
	Media(&cfg, sess, assets, policy)
	if err := Model(ctx, route, &cfg); err != nil {
		return nil, err
	}
	a, err := llmagent.New(cfg)
	if err != nil {
		return nil, err
	}
	db := session.InMemoryService()
	run, err := runner.New(runner.Config{AppName: "test", Agent: a, SessionService: db, AutoCreateSession: true})
	if err != nil {
		return nil, err
	}
	var out Output
	var result []harness.RunEvent
	for event, err := range run.Run(ctx, "u", "s", msg, agent.RunConfig{StreamingMode: agent.StreamingModeSSE, MaxLLMCalls: 1}) {
		if err != nil {
			return result, err
		}
		events, err := out.Events(event)
		result = append(result, events...)
		if err != nil {
			return result, err
		}
	}
	stored, err := db.Get(ctx, &session.GetRequest{AppName: "test", UserID: "u", SessionID: "s"})
	if err != nil {
		return result, err
	}
	for event := range stored.Session.Events().All() {
		data, err := json.Marshal(event)
		if err != nil {
			t.Error(err)
		}
		if bytes.Contains(data, []byte("inlineData")) || bytes.Contains(data, []byte("secret")) {
			t.Error("model bytes or credential persisted in session")
		}
	}
	return result, nil
}

func TestModelRoutesAndMedia(t *testing.T) {
	t.Setenv("OPENAI_CUSTOM_HEADERS", "X-Private: secret\nAuthorization: secret")
	t.Setenv("OPENAI_API_KEY", "secret-from-env")
	t.Setenv("OPENAI_ADMIN_KEY", "secret-from-env")
	t.Setenv("OPENAI_ORG_ID", "secret-org")
	t.Setenv("OPENAI_PROJECT_ID", "secret-project")
	t.Setenv("OPENAI_BASE_URL", "http://127.0.0.1:1/")
	assets := testAssets{"image": []byte("\x89PNG\r\n\x1a\nimage"), "audio": []byte("wav-data"), "file": []byte("private attachment")}
	for _, tc := range []struct {
		api              harness.ModelAPI
		param            harness.OutputTokenParameter
		key, path, field string
	}{
		{harness.ModelAPIAuto, harness.OutputTokensAuto, "", "chat/completions", "max_completion_tokens"},
		{harness.ModelAPIChatCompletions, harness.OutputTokensLegacy, "secret-host", "chat/completions", "max_tokens"},
		{harness.ModelAPIResponses, harness.OutputTokensAuto, "secret-host", "responses", "max_output_tokens"},
	} {
		t.Run(string(tc.api), func(t *testing.T) {
			input := []harness.Content{{Type: "text", Text: "look"}, assets.content("image", "image/png"), assets.content("file", "application/pdf")}
			responses := tc.api == harness.ModelAPIResponses
			if !responses {
				input = append(input, assets.content("audio", "audio/wav"))
			}
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				auth := ""
				if tc.key != "" {
					auth = "Bearer " + tc.key
				}
				if r.Header.Get("Authorization") != auth || r.Header.Get("X-Private") != "" || r.Header.Get("OpenAI-Project") != "" || r.Header.Get("OpenAI-Organization") != "" {
					t.Error("ambient model credentials escaped to the provider")
				}
				if r.URL.Path != "/v1/"+tc.path || !gjson.GetBytes(body, "stream").Bool() || gjson.GetBytes(body, "model").String() != "fixture" {
					t.Error("incorrect model route")
				}
				for _, field := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens"} {
					v := gjson.GetBytes(body, field)
					if (field == tc.field && v.Int() != 128) || (field != tc.field && v.Exists()) {
						t.Errorf("wrong token field %s=%s", field, v)
					}
				}
				if !bytes.Contains(body, []byte(base64.StdEncoding.EncodeToString(assets["image"]))) || !bytes.Contains(body, []byte("read_attachment")) || bytes.Contains(body, assets["file"]) {
					t.Error("incorrect asset projection")
				}
				w.Header().Set("Content-Type", "text/event-stream")
				if responses {
					fmt.Fprint(w, "data: "+`{"type":"response.reasoning_summary_text.delta","delta":"why"}`+"\n\n")
					fmt.Fprint(w, "data: "+`{"type":"response.output_text.delta","delta":"ok"}`+"\n\n")
					fmt.Fprint(w, "data: "+`{"type":"response.completed","response":{"id":"r","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15,"input_tokens_details":{"cached_tokens":2},"output_tokens_details":{"reasoning_tokens":1}}}}`+"\n\n")
				} else {
					if !bytes.Contains(body, []byte("input_audio")) || !bytes.Contains(body, []byte(base64.StdEncoding.EncodeToString(assets["audio"]))) || bytes.Contains(body, []byte(audioPrefix)) {
						t.Error("incorrect audio projection")
					}
					fmt.Fprint(w, "data: "+`{"id":"a","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}`+"\n\n")
					fmt.Fprint(w, "data: "+`{"id":"a","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15,"prompt_tokens_details":{"cached_tokens":2},"completion_tokens_details":{"reasoning_tokens":1}}}`+"\n\ndata: [DONE]\n\n")
				}
			}))
			defer server.Close()
			route := harness.ModelRoute{API: tc.api, Model: "fixture", Provider: "openai-compatible", BaseURL: server.URL + "/v1", APIKey: tc.key, OutputTokenParameter: tc.param}
			events, err := runModel(t, t.Context(), route, input, assets, harness.MediaConfig{VisionModels: []string{"selected"}, AudioModels: []string{"selected"}})
			if err != nil {
				t.Fatal(err)
			}
			var text, reason string
			var billed int
			for _, event := range events {
				switch event.Kind {
				case "text_delta":
					text += event.Text
				case "reasoning_delta":
					reason += event.Text
				case "usage":
					billed++
					if *event.Usage != (harness.Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15, ReasoningTokens: 1, CachedTokens: 2}) {
						t.Errorf("wrong billing: %+v", event.Usage)
					}
				}
			}
			if calls.Load() != 1 || text != "ok" || (responses && reason != "why") || billed != 1 {
				t.Errorf("requests=%d text=%q reason=%q bills=%d", calls.Load(), text, reason, billed)
			}
		})
	}
}

func TestRouteCancellationAndErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		want   error
	}{
		{"cancel", 0, context.Canceled}, {"timeout", 0, harness.StopFirstTokenTimeout},
		{"429", 429, harness.ErrModelRateLimited}, {"unavailable", 503, harness.ErrModelUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if tc.name == "timeout" {
				t.Setenv("DEERFLOW_MODEL_FIRST_TOKEN_TIMEOUT", "100ms")
			}
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				io.Copy(io.Discard, r.Body)
				if tc.status != 0 {
					http.Error(w, `{"error":{"message":"secret-host","code":"denied"}}`, tc.status)
					return
				}
				if tc.name == "cancel" {
					cancel()
				}
				select {
				case <-r.Context().Done():
				case <-time.After(2 * time.Second):
					t.Error("provider request was not cancelled")
				}
			}))
			defer server.Close()
			route := harness.ModelRoute{Model: "fixture", BaseURL: server.URL + "/v1", APIKey: "secret-host"}
			_, err := runModel(t, ctx, route, []harness.Content{{Text: "hello"}}, nil, harness.MediaConfig{})
			if !errors.Is(err, tc.want) || strings.Contains(err.Error(), "secret-host") || calls.Load() != 1 {
				t.Errorf("requests=%d error=%v want %v", calls.Load(), err, tc.want)
			}
		})
	}
}
