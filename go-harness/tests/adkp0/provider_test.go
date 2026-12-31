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
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/internal/toolargs"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/packages/ssestream"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/model/openaimodel"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/genai"
)

var (
	providerMissingTerminal = errors.New("stream ended without a terminal provider frame")
	providerInvalidObject   = errors.New("invalid tool argument object or duplicate key")
)

type providerTrace struct {
	requests, effects int32
	usage             []int32
	deltas, final     string
	err               error
}

func TestProviderSSE(t *testing.T) {
	nativeOnly := os.Getenv("ADK_P0_NATIVE_ONLY") == "1"
	for _, api := range []openaimodel.API{openaimodel.APIChatCompletions, openaimodel.APIResponses} {
		t.Run(string(api), func(t *testing.T) {
			for _, guarded := range []bool{false, true} {
				if guarded && nativeOnly {
					continue
				}
				name := "native"
				if guarded {
					name = "guarded"
				}
				t.Run(name+"/round_trip", func(t *testing.T) {
					got := providerRun(t, api, "ok", guarded)
					if got.err != nil || got.requests != 2 || got.effects != 1 || got.deltas != "ready" || got.final != "ready" || len(got.usage) != 2 || got.usage[0] != 13 || got.usage[1] != 17 {
						t.Errorf("GAP: expected one tool, two billed calls and one streamed answer, got %+v (error %v)", got, got.err)
					}
				})
			}
			for _, fault := range []string{"malformed", "disconnect", "truncated_args", "missing_terminal", "duplicate_key"} {
				t.Run(fault, func(t *testing.T) {
					native := providerRun(t, api, fault, false)
					t.Logf("native: requests=%d effects=%d err=%v", native.requests, native.effects, native.err)
					got := native
					switch fault {
					case "malformed", "disconnect":
						if got.deltas != "partial" {
							t.Errorf("GAP: expected one visible delta before stream error, got %q", got.deltas)
						}
					case "missing_terminal", "duplicate_key":
						if nativeOnly {
							if native.err == nil || native.effects != 0 || native.requests != 1 {
								t.Errorf("GAP: native %s accepted %s: requests=%d effects=%d err=%v", api, fault, native.requests, native.effects, native.err)
							}
							return
						}
						got = providerRun(t, api, fault, true)
						t.Logf("guarded: requests=%d effects=%d err=%v", got.requests, got.effects, got.err)
						want := providerMissingTerminal
						if fault == "duplicate_key" {
							want = providerInvalidObject
						}
						if !errors.Is(got.err, want) {
							t.Errorf("GAP: expected callback to stop on %v, got %v", want, got.err)
						}
					}
					if got.err == nil || got.requests != 1 || got.effects != 0 || got.final != "" {
						t.Errorf("GAP: invalid stream must stop before any effect, retry or final answer, got %+v (error %v)", got, got.err)
					}
				})
			}
		})
	}
}

// One malformed sibling must prevent both effects, even when call_1 has
// already streamed valid arguments. A valid pair controls for overblocking.
func TestProviderSSEBatch(t *testing.T) {
	nativeOnly := os.Getenv("ADK_P0_NATIVE_ONLY") == "1"
	for _, api := range []openaimodel.API{openaimodel.APIChatCompletions, openaimodel.APIResponses} {
		for _, fault := range []string{"ok", "truncated_args", "duplicate_key"} {
			t.Run(string(api)+"/"+fault, func(t *testing.T) {
				for _, guarded := range []bool{false, true} {
					if guarded && nativeOnly {
						continue
					}
					got := providerRun(t, api, "batch_"+fault, guarded)
					t.Logf("guarded=%t requests=%d effects=%d err=%v", guarded, got.requests, got.effects, got.err)
					if fault == "ok" {
						if got.err != nil || got.requests != 2 || got.effects != 2 || got.final != "ready" {
							t.Errorf("GAP: valid batch failed, guarded=%t", guarded)
						}
						continue
					}
					if fault == "duplicate_key" {
						if !guarded && !nativeOnly {
							continue // Observe the unprotected path, then verify the callback.
						}
						if guarded && !errors.Is(got.err, providerInvalidObject) {
							t.Errorf("GAP: second call's escaped duplicate key went undetected: %v", got.err)
						}
					}
					if got.err == nil || got.requests != 1 || got.effects != 0 || got.final != "" {
						t.Errorf("GAP: batch with %s in call_2 must stop before either tool, guarded=%t requests=%d effects=%d", fault, guarded, got.requests, got.effects)
					}
				}
			})
		}
	}
}

func providerIsolateEnvironment(t *testing.T) {
	t.Helper()
	for _, key := range []string{"OPENAI_API_KEY", "OPENAI_ADMIN_KEY", "OPENAI_ORG_ID", "OPENAI_PROJECT_ID", "OPENAI_CUSTOM_HEADERS", "OPENAI_WEBHOOK_SECRET"} {
		t.Setenv(key, "")
	}
}

// Capture only tiny synthetic fixtures. Each buffer belongs to one sequential
// test invocation, never to concurrent requests or real provider traffic.
func providerCapture(raw *bytes.Buffer) option.RequestOption {
	return option.WithMiddleware(func(r *http.Request, next option.MiddlewareNext) (*http.Response, error) {
		resp, err := next(r)
		if err == nil {
			raw.Reset()
			resp.Body = struct {
				io.Reader
				io.Closer
			}{io.TeeReader(resp.Body, raw), resp.Body}
		}
		return resp, err
	})
}

// Drive the real Runner with a local provider. The tool's only side effect is
// an in-memory counter, including in the unguarded negative controls.
func providerRun(t *testing.T, api openaimodel.API, fault string, guarded bool) providerTrace {
	t.Helper()
	providerIsolateEnvironment(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var requests, effects, second atomic.Int32
	batch := strings.HasPrefix(fault, "batch_")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := requests.Add(1)
		if n > 2 {
			http.Error(w, "unexpected replay", http.StatusBadRequest)
			return
		}
		providerCheckRequest(t, r, api, n, batch)
		w.Header().Set("Content-Type", "text/event-stream")
		for _, data := range providerFrames(api, n, fault) {
			fmt.Fprintf(w, "data: %s\n\n", data)
			w.(http.Flusher).Flush()
		}
		if fault == "disconnect" && n == 1 {
			// Cut off chunked HTTP without a terminating chunk.
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			conn.Close()
		}
	}))
	defer server.Close()
	opts := []option.RequestOption{option.WithMaxRetries(0), option.WithJSONSet("store", false)}
	var raw bytes.Buffer
	if guarded {
		opts = append(opts, providerCapture(&raw))
	}
	llm, err := openaimodel.NewModel(ctx, "local-fixture", &openaimodel.ClientConfig{
		API: api, APIKey: "fake-p0", BaseURL: server.URL + "/v1", HTTPClient: server.Client(), Options: opts,
	})
	if err != nil {
		t.Fatal(err)
	}
	type input struct {
		Path string `json:"path"`
	}
	type result struct {
		Value string `json:"value"`
	}
	lookup, err := functiontool.New(functiontool.Config{Name: "lookup", Description: "Read a test value."}, func(ctx agent.Context, in input) (result, error) {
		effects.Add(1)
		if batch && ctx.FunctionCallID() == "call_2" {
			if second.Add(1) != 1 || in.Path != "ok" {
				t.Error("second tool was replayed or its path changed")
			}
		} else if ctx.FunctionCallID() != "call_1" || (batch && in.Path != "first") || (!batch && in.Path != "ok") {
			t.Error("tool call ID or path changed")
		}
		return result{"fixture_result"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := llmagent.Config{Name: "probe", Model: llm, Tools: []tool.Tool{lookup}, GenerateContentConfig: &genai.GenerateContentConfig{MaxOutputTokens: 128}}
	if guarded {
		cfg.AfterModelCallbacks = []llmagent.AfterModelCallback{func(_ agent.Context, resp *model.LLMResponse, err error) (*model.LLMResponse, error) {
			if err != nil || resp == nil || resp.Partial {
				return nil, err
			}
			if !resp.TurnComplete || resp.FinishReason != genai.FinishReasonStop {
				return nil, providerMissingTerminal
			}
			if calls := slices.Collect(resp.FunctionCalls()); len(calls) > 0 {
				return nil, providerCheckRaw(raw.Bytes(), len(calls))
			}
			return nil, nil
		}}
	}
	a, err := llmagent.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	run, err := runner.NewInMemory("provider_p0", a)
	if err != nil {
		t.Fatal(err)
	}
	var trace providerTrace
	msg := genai.NewContentFromText("look up ok", genai.RoleUser)
	for event, err := range run.Run(ctx, "user_p0", "session_p0", msg, agent.RunConfig{StreamingMode: agent.StreamingModeSSE, MaxLLMCalls: 2}) {
		if err != nil {
			trace.err = err
			break
		}
		if u := event.UsageMetadata; u != nil {
			if event.Partial || u.PromptTokenCount+u.CandidatesTokenCount+u.ThoughtsTokenCount != u.TotalTokenCount || u.CachedContentTokenCount != 2 || u.ThoughtsTokenCount != 1 {
				t.Errorf("GAP: inconsistent usage on streamed event: %+v", u)
			}
			trace.usage = append(trace.usage, u.TotalTokenCount)
		}
		if event.Content != nil {
			for _, p := range event.Content.Parts {
				if event.Partial {
					trace.deltas += p.Text
				} else {
					trace.final += p.Text
				}
			}
		}
	}
	trace.requests, trace.effects = requests.Load(), effects.Load()
	if fault == "batch_ok" && second.Load() != 1 {
		t.Error("GAP: expected one execution each for call_1 and call_2")
	}
	return trace
}

func providerCheckRequest(t *testing.T, r *http.Request, api openaimodel.API, n int32, batch bool) {
	t.Helper()
	var req struct {
		Stream        bool
		Store         *bool
		Model         string
		Tools         []json.RawMessage
		StreamOptions struct {
			IncludeUsage bool `json:"include_usage"`
		} `json:"stream_options"`
		MaxCompletion int `json:"max_completion_tokens"`
		MaxOutput     int `json:"max_output_tokens"`
		Messages      []struct {
			Role    string
			CallID  string `json:"tool_call_id"`
			Content json.RawMessage
		}
		Input []struct {
			Type   string
			CallID string `json:"call_id"`
			Output string
		}
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		t.Error(err)
		return
	}
	if r.Method != "POST" || r.Header.Get("Authorization") != "Bearer fake-p0" || !req.Stream || req.Store == nil || *req.Store || req.Model != "local-fixture" || len(req.Tools) != 1 || !bytes.Contains(req.Tools[0], []byte("lookup")) {
		t.Error("unexpected provider request configuration")
	}
	var found, want []string
	if n == 2 {
		want = []string{"call_1"}
		if batch {
			want = append(want, "call_2")
		}
	}
	if api == openaimodel.APIChatCompletions {
		if r.URL.Path != "/v1/chat/completions" || req.MaxCompletion != 128 || !req.StreamOptions.IncludeUsage {
			t.Error("incorrect Chat Completions path, limit or usage request")
		}
		for _, m := range req.Messages {
			if m.Role == "tool" {
				if !bytes.Contains(m.Content, []byte("fixture_result")) {
					t.Error("missing Chat tool output")
				}
				found = append(found, m.CallID)
			}
		}
	} else {
		if r.URL.Path != "/v1/responses" || req.MaxOutput != 128 {
			t.Error("incorrect Responses path or limit")
		}
		for _, i := range req.Input {
			if i.Type == "function_call_output" {
				if !strings.Contains(i.Output, "fixture_result") {
					t.Error("missing Responses tool output")
				}
				found = append(found, i.CallID)
			}
		}
	}
	if !slices.Equal(found, want) {
		t.Errorf("GAP: tool result IDs %v want %v", found, want)
	}
}

// The missing-terminal fixture ends after syntactically complete arguments
// but before the turn commits. A JSON parse alone cannot authorize that tool.
func providerFrames(api openaimodel.API, n int32, fault string) []string {
	fault, batch := strings.CutPrefix(fault, "batch_")
	args := `{"path":"ok"}`
	if fault == "duplicate_key" {
		args = `{"path":"first","pa\u0074h":"ok"}`
	} else if fault == "truncated_args" {
		args = `{"path":"ok`
	}
	calls := []string{args}
	if batch {
		calls = []string{`{"path":"first"}`, args}
	}
	var frames []string
	if api == openaimodel.APIChatCompletions {
		if n == 2 {
			return []string{
				`{"id":"chat2","choices":[{"index":0,"delta":{"content":"rea"}}]}`,
				`{"id":"chat2","choices":[{"index":0,"delta":{"content":"dy"},"finish_reason":"stop"}]}`,
				`{"id":"chat2","choices":[],"usage":{"prompt_tokens":12,"completion_tokens":5,"total_tokens":17,"prompt_tokens_details":{"cached_tokens":2},"completion_tokens_details":{"reasoning_tokens":1}}}`, "[DONE]",
			}
		}
		for i, a := range calls {
			frames = append(frames,
				fmt.Sprintf(`{"id":"chat1","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":%d,"id":"call_%d","type":"function","function":{"name":"lookup","arguments":%q}}]}}]}`, i, i+1, a[:7]),
				fmt.Sprintf(`{"id":"chat1","choices":[{"index":0,"delta":{"tool_calls":[{"index":%d,"function":{"arguments":%q}}]}}]}`, i, a[7:]))
		}
		if batch || fault == "ok" || fault == "duplicate_key" {
			return append(frames, `{"id":"chat1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`, `{"id":"chat1","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":3,"total_tokens":13,"prompt_tokens_details":{"cached_tokens":2},"completion_tokens_details":{"reasoning_tokens":1}}}`, "[DONE]")
		}
	} else {
		if n == 2 {
			return []string{
				`{"type":"response.output_text.delta","delta":"rea"}`,
				`{"type":"response.output_text.delta","delta":"dy"}`,
				`{"type":"response.completed","response":{"id":"resp2","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ready"}]}],"usage":{"input_tokens":12,"output_tokens":5,"total_tokens":17,"input_tokens_details":{"cached_tokens":2},"output_tokens_details":{"reasoning_tokens":1}}}}`,
			}
		}
		var output []string
		for i, a := range calls {
			frames = append(frames,
				fmt.Sprintf(`{"type":"response.output_item.added","output_index":%d,"item":{"type":"function_call","id":"fc_%d","call_id":"call_%d","name":"lookup"}}`, i, i+1, i+1),
				fmt.Sprintf(`{"type":"response.function_call_arguments.delta","output_index":%d,"item_id":"fc_%d","delta":%q}`, i, i+1, a),
				fmt.Sprintf(`{"type":"response.function_call_arguments.done","output_index":%d,"item_id":"fc_%d","arguments":%q}`, i, i+1, a))
			output = append(output, fmt.Sprintf(`{"type":"function_call","id":"fc_%d","name":"lookup","call_id":"call_%d","arguments":%q}`, i+1, i+1, a))
		}
		if batch || fault == "ok" || fault == "duplicate_key" {
			return append(frames, fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp1","status":"completed","output":[%s],"usage":{"input_tokens":10,"output_tokens":3,"total_tokens":13,"input_tokens_details":{"cached_tokens":2},"output_tokens_details":{"reasoning_tokens":1}}}}`, strings.Join(output, ",")))
		}
	}
	if fault == "malformed" || fault == "disconnect" {
		first := `{"type":"response.output_text.delta","delta":"partial"}`
		if api == openaimodel.APIChatCompletions {
			first = `{"id":"chat1","choices":[{"index":0,"delta":{"content":"partial"}}]}`
		}
		frames = append([]string{first}, frames...)
	}
	if fault == "malformed" {
		frames = append(frames, `{"broken":`)
	}
	return frames
}

// Only for the flat calls in these fixtures. Verify that an official
// transport hook can still see escaped duplicate keys lost in FunctionCall.Args.
func providerCheckRaw(raw []byte, count int) error {
	stream := ssestream.NewDecoder(&http.Response{Body: io.NopCloser(bytes.NewReader(raw))})
	defer stream.Close()
	args := make(map[int]string)
	for stream.Next() {
		data := bytes.TrimSpace(stream.Event().Data)
		if string(data) == "[DONE]" {
			break
		}
		var frame struct {
			Type     string
			Response struct {
				Output []struct{ Type, Arguments string }
			}
			Choices []struct {
				Delta struct {
					Calls []struct {
						Index    int
						Function struct{ Arguments string }
					} `json:"tool_calls"`
				}
			}
		}
		if err := json.Unmarshal(data, &frame); err != nil {
			return err
		}
		if frame.Type == "response.completed" {
			for _, item := range frame.Response.Output {
				if item.Type == "function_call" {
					args[len(args)] = item.Arguments
				}
			}
		}
		for _, choice := range frame.Choices {
			for _, call := range choice.Delta.Calls {
				args[call.Index] += call.Function.Arguments
			}
		}
	}
	if stream.Err() != nil {
		return stream.Err()
	}
	if len(args) != count {
		return fmt.Errorf("raw call count %d does not match ADK's %d", len(args), count)
	}
	for i := range count {
		if _, ok := toolargs.Object([]byte(args[i])); !ok {
			return fmt.Errorf("call %d: %w", i+1, providerInvalidObject)
		}
	}
	return nil
}
