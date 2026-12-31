package adkp0

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/packages/ssestream"
	"github.com/openai/openai-go/v3/responses"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/model/openaimodel"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/genai"
)

// Mirrors TestResponsesAdapterOpaqueHistorySurvivesSQLite. With store:false
// the next request must carry the encrypted reasoning item and provider item
// ID, in addition to the logical ID that links the function to its result.
func TestProviderResponsesOpaqueHistorySQLite(t *testing.T) {
	nativeOnly := os.Getenv("ADK_P0_NATIVE_ONLY") == "1"
	for _, guarded := range []bool{false, true} {
		if guarded && nativeOnly {
			continue
		}
		name := "native"
		if guarded {
			name = "metadata_and_options"
		}
		t.Run(name, func(t *testing.T) {
			providerIsolateEnvironment(t)
			path := filepath.Join(t.TempDir(), "provider.sqlite")
			var requests, effects atomic.Int32
			var opaque, itemID, paired atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Include []string
					Store   *bool
					Input   []struct {
						Type, ID, Name, Arguments, Output string
						CallID                            string `json:"call_id"`
						Encrypted                         string `json:"encrypted_content"`
					}
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					return
				}
				if r.URL.Path != "/v1/responses" || req.Store == nil || *req.Store || !slices.Contains(req.Include, "reasoning.encrypted_content") {
					t.Error("expected stateless Responses requests with encrypted reasoning enabled")
				}
				w.Header().Set("Content-Type", "text/event-stream")
				switch requests.Add(1) {
				case 1:
					fmt.Fprintf(w, "data: %s\n\n", `{"type":"response.completed","response":{"id":"resp1","status":"completed","output":[{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"opaque-fixture"},{"type":"function_call","id":"fc_item","call_id":"call_1","name":"lookup","arguments":"{\"path\":\"ok\"}","status":"completed"}]}}`)
				case 2:
					for i, item := range req.Input {
						if item.Type != "function_call" || item.CallID != "call_1" || item.Name != "lookup" || item.Arguments != `{"path":"ok"}` {
							continue
						}
						itemID.Store(item.ID == "fc_item")
						if i > 0 {
							prev := req.Input[i-1]
							opaque.Store(prev.Type == "reasoning" && prev.ID == "rs_1" && prev.Encrypted == "opaque-fixture")
						}
						if i+1 < len(req.Input) {
							next := req.Input[i+1]
							paired.Store(next.Type == "function_call_output" && next.CallID == item.CallID && strings.Contains(next.Output, "fixture_result"))
						}
					}
					for _, data := range providerFrames(openaimodel.APIResponses, 2, "ok") {
						fmt.Fprintf(w, "data: %s\n\n", data)
					}
				default:
					t.Error("unexpected additional model request")
				}
			}))
			defer server.Close()
			// openSessionDB registers pool.Close with the subtest. The second
			// turn cannot use the first connection, agent, model or callback.
			for i, prompt := range []string{"look up ok", "continue"} {
				if !t.Run(fmt.Sprintf("turn_%d", i+1), func(t *testing.T) {
					service := openSessionDB(t, path)
					if i == 0 {
						createSession(t, service)
					}
					providerHistoryTurn(t, service, server, prompt, guarded, &effects)
					if requests.Load() != int32(i+1) || effects.Load() != 1 {
						t.Errorf("GAP: requests=%d effects=%d after turn %d", requests.Load(), effects.Load(), i+1)
					}
				}) {
					return
				}
			}
			t.Logf("after reopen: opaque=%t itemID=%t callIDAndResult=%t", opaque.Load(), itemID.Load(), paired.Load())
			if !paired.Load() || (nativeOnly || guarded) && (!opaque.Load() || !itemID.Load()) {
				t.Errorf("GAP: %s lost Responses history after SQLite reopen: opaque=%t itemID=%t callIDAndResult=%t", name, opaque.Load(), itemID.Load(), paired.Load())
			}
			// Re-open the same session against another endpoint. Ordinary
			// history must still be available without the private fields.
			other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil || !bytes.Contains(body, []byte("fixture_result")) || bytes.Contains(body, []byte("opaque-fixture")) ||
					bytes.Contains(body, []byte("rs_1")) || bytes.Contains(body, []byte("fc_item")) {
					t.Error("GAP: incorrect Responses history after changing endpoint")
				}
				requests.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				for _, data := range providerFrames(openaimodel.APIResponses, 2, "ok") {
					fmt.Fprintf(w, "data: %s\n\n", data)
				}
			}))
			defer other.Close()
			providerHistoryTurn(t, openSessionDB(t, path), other, "new endpoint", guarded, &effects)
			if requests.Load() != 3 || effects.Load() != 1 {
				t.Errorf("GAP: requests=%d effects=%d after changing endpoint", requests.Load(), effects.Load())
			}
		})
	}
}

func providerHistoryTurn(t *testing.T, service session.Service, server *httptest.Server, prompt string, guarded bool, effects *atomic.Int32) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	type input struct {
		Path string `json:"path"`
	}
	type result struct {
		Value string `json:"value"`
	}
	lookup, err := functiontool.New(functiontool.Config{Name: "lookup", Description: "Read a test value."}, func(ctx agent.Context, in input) (result, error) {
		effects.Add(1)
		ctx.Actions().SkipSummarization = true
		return result{"fixture_result"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	opts := []option.RequestOption{option.WithMaxRetries(0), option.WithJSONSet("store", false), option.WithJSONSet("include", []string{"reasoning.encrypted_content"})}
	cfg := llmagent.Config{Name: "probe", Tools: []tool.Tool{lookup}}
	if guarded {
		var raw bytes.Buffer
		saved, err := service.Get(ctx, &session.GetRequest{AppName: "deerflow", UserID: "user", SessionID: "session"})
		if err != nil {
			t.Fatal(err)
		}
		for e := range saved.Session.Events().All() {
			if pair, ok := e.CustomMetadata["provider_pair"].(string); ok && e.CustomMetadata["provider_origin"] == server.URL {
				opts = append(opts, option.WithMiddleware(providerRestorePair(pair)))
			}
		}
		opts = append(opts, providerCapture(&raw))
		cfg.AfterModelCallbacks = []llmagent.AfterModelCallback{func(_ agent.Context, r *model.LLMResponse, err error) (*model.LLMResponse, error) {
			if err != nil || r == nil || r.Partial {
				return nil, err
			}
			for range r.FunctionCalls() {
				decoder := ssestream.NewDecoder(&http.Response{Body: io.NopCloser(bytes.NewReader(raw.Bytes()))})
				stream := ssestream.NewStream[responses.ResponseStreamEventUnion](decoder, nil)
				defer stream.Close()
				for stream.Next() {
					if ev := stream.Current(); ev.Type == "response.completed" {
						if r.CustomMetadata == nil {
							r.CustomMetadata = map[string]any{}
						}
						r.CustomMetadata["provider_pair"] = ev.AsResponseCompleted().Response.JSON.Output.Raw()
						r.CustomMetadata["provider_origin"] = server.URL
						return r, nil
					}
				}
				return nil, errors.New("missing completed Responses output")
			}
			return nil, nil
		}}
	}
	cfg.Model, err = openaimodel.NewModel(ctx, "local-fixture", &openaimodel.ClientConfig{
		API: openaimodel.APIResponses, APIKey: "fake-p0", BaseURL: server.URL + "/v1", HTTPClient: server.Client(), Options: opts,
	})
	if err != nil {
		t.Fatal(err)
	}
	a, err := llmagent.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	run, err := runner.New(runner.Config{AppName: "deerflow", Agent: a, SessionService: service})
	if err != nil {
		t.Fatal(err)
	}
	for e, err := range run.Run(ctx, "user", "session", genai.NewContentFromText(prompt, genai.RoleUser), agent.RunConfig{StreamingMode: agent.StreamingModeSSE, MaxLLMCalls: 1}) {
		if err != nil {
			t.Fatalf("GAP: Responses turn: %v", err)
		}
		b, err := json.Marshal(e.Content)
		if err != nil || bytes.Contains(b, []byte("opaque-fixture")) {
			t.Error("GAP: private item must not become conversation content")
		}
	}
}

// Probe only one adjacent reasoning/call pair in an unchanged fixture. Keep
// ADK's generated request, matching its current call before restoring the two
// provider fields. Never reinsert a removed call or replace edited arguments.
func providerRestorePair(pair string) option.Middleware {
	return func(r *http.Request, next option.MiddlewareNext) (*http.Response, error) {
		var saved []json.RawMessage
		var prior responses.ResponseOutputItemUnion
		if json.Unmarshal([]byte(pair), &saved) != nil || len(saved) != 2 || json.Unmarshal(saved[1], &prior) != nil || prior.Type != "function_call" {
			return nil, errors.New("invalid stored pair")
		}
		var req map[string]json.RawMessage
		err := json.NewDecoder(r.Body).Decode(&req)
		r.Body.Close()
		if err != nil {
			return nil, err
		}
		var in []json.RawMessage
		if err := json.Unmarshal(req["input"], &in); err != nil {
			return nil, err
		}
		for i, item := range in {
			var c responses.ResponseOutputItemUnion
			if json.Unmarshal(item, &c) == nil && c.Type == "function_call" && c.CallID == prior.CallID && c.Name == prior.Name && c.Arguments.OfString == prior.Arguments.OfString {
				in = slices.Replace(in, i, i+1, saved...)
				break
			}
		}
		req["input"], err = json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body, err := json.Marshal(req)
		if err != nil {
			return nil, err
		}
		r.ContentLength = int64(len(body))
		r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
		r.Body, _ = r.GetBody()
		return next(r)
	}
}
