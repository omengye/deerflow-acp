package eino

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/modelstreamtest"
	"github.com/omengye/deerflow-acp/go-harness/internal/telemetry"
	"github.com/tidwall/gjson"
)

const cacheRefusal = `{"error":{"message":"Unsupported parameter: 'messages[0].content[0].cache_control'","code":"unsupported_parameter","param":"messages[0].content[0].cache_control"}}`
const cacheSuccess = `{"choices":[{"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":8,"total_tokens":108,"prompt_tokens_details":{"cached_tokens":75}}}`
const responseSuccess = `data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}],"usage":{"input_tokens":100,"output_tokens":8,"total_tokens":108,"input_tokens_details":{"cached_tokens":0}}}}

`

func testStreamModel(t *testing.T, url string, api harness.ModelAPI, modelName string) model.ToolCallingChatModel {
	t.Helper()
	m, err := newModel(t.Context(), Config{Provider: "openai-compatible", API: api, Model: modelName, BaseURL: url, APIKey: "fixture"}, modelName)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func testMeteredModel(t *testing.T, inner model.ToolCallingChatModel) *trackedModel {
	t.Helper()
	m := &trackedModel{nativeEndpoint: true, inner: inner, io: newRunIO(t.Context()), budget: &runBudget{limits: harness.BudgetLimits{MaxModelCalls: 8}}, sink: &eventSink{}, stablePrefix: "fixed"}
	t.Cleanup(m.io.closeAndWait)
	return m
}

func TestPromptCacheMarkedFallback(t *testing.T) {
	for _, mode := range []string{"http", "sse", "http-stream", "sse-stream"} {
		t.Run(mode, func(t *testing.T) {
			var count atomic.Int32
			var mu sync.Mutex
			var timings []*harness.ModelTiming
			var settled int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				n := count.Add(1)
				content := gjson.GetBytes(raw, "messages.0.content")
				if n == 1 || n == 4 {
					if content.Get("0.text").Str != "fixed" || content.Get("0.cache_control.type").Str != "ephemeral" || content.Get("1.text").Str != " fresh" || content.Get("1.cache_control").Exists() {
						t.Errorf("unexpected marker %s", content.Raw)
					}
				} else if content.Str != "fixed fresh" || strings.Contains(string(raw), "cache_control") {
					t.Errorf("retry mutated message: %s", content.Raw)
				}
				if n == 1 {
					if strings.HasPrefix(mode, "http") {
						w.WriteHeader(400)
						fmt.Fprint(w, cacheRefusal)
					} else {
						w.Header().Set("Content-Type", "text/event-stream")
						fmt.Fprint(w, ": ping\r\n\r\nevent: error\r\ndata: ")
						w.(http.Flusher).Flush()
						fmt.Fprint(w, cacheRefusal+"\r\n\r\n")
					}
					return
				}
				_ = modelstreamtest.WriteJSON(w, cacheSuccess)
			}))
			defer server.Close()
			t.Setenv("DEERFLOW_MODEL_CACHE_CONTROL_ENDPOINTS", server.URL+"/")
			m := testMeteredModel(t, testStreamModel(t, server.URL, harness.ModelAPIChatCompletions, "first"))
			m.sink.callback = func(_ context.Context, e harness.RunEvent) error {
				mu.Lock()
				defer mu.Unlock()
				if e.Timing != nil {
					timings = append(timings, e.Timing)
				}
				if e.Kind == "usage" {
					settled++
				}
				return nil
			}
			input := []*schema.Message{schema.SystemMessage("fixed fresh"), schema.UserMessage("private question")}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			invoke := func() {
				t.Helper()
				if strings.HasSuffix(mode, "stream") {
					stream, err := m.Stream(ctx, input)
					if err != nil {
						t.Fatal(err)
					}
					defer stream.Close()
					var text string
					for {
						part, err := stream.Recv()
						if errors.Is(err, io.EOF) {
							break
						}
						if err != nil {
							t.Fatal(err)
						}
						text += part.Content
					}
					if text != "done" {
						t.Fatalf("got %q", text)
					}
				} else {
					msg, err := m.Generate(ctx, input)
					if err != nil || msg.Content != "done" {
						t.Fatalf("result=%v error=%v", msg, err)
					}
				}
			}
			invoke()
			// A fresh adapter inherits the negative capability, another model does not.
			m.inner = testStreamModel(t, server.URL, harness.ModelAPIChatCompletions, "first")
			invoke()
			m.inner = testStreamModel(t, server.URL, harness.ModelAPIChatCompletions, "second")
			invoke()
			m.io.closeAndWait()
			mu.Lock()
			defer mu.Unlock()
			encoded, _ := json.Marshal(timings)
			if count.Load() != 4 || len(timings) != 4 || settled != 4 || m.budget.modelCalls != 4 || m.budget.held != 0 || input[0].Content != "fixed fresh" {
				t.Fatalf("calls=%d timings=%s usage=%d", count.Load(), encoded, settled)
			}
			if timings[0].StopReason != "cache_control_rejected" || timings[0].FirstTokenMS != nil || !timings[0].Estimated || timings[1].RequestAttempt != 2 || timings[2].RequestAttempt != 1 {
				t.Fatalf("attempts %+v %+v", timings[0], timings[1])
			}
			good := timings[1]
			if good.FirstTokenMS == nil || good.StopReason != "completed" || good.FinishReason != "stop" || good.InputTokens != 100 || good.OutputTokens != 8 || good.CacheHitRatio == nil || *good.CacheHitRatio != 0.75 || *good.UncachedTokens != 25 || *good.CachedTokens != 75 {
				t.Fatalf("cache timing=%+v", good)
			}
			if strings.Contains(string(encoded), "private") || strings.Contains(string(encoded), "fresh") {
				t.Fatal("prompt leaked into timing")
			}
		})
	}
}

func TestPromptCacheRetryExclusions(t *testing.T) {
	for _, mode := range []string{"not-enabled", "unrelated", "auth", "output", "usage", "budget", "storage", "cancel", "twice", "prefix-changed", "auxiliary", "wrong-endpoint"} {
		t.Run(mode, func(t *testing.T) {
			var requests atomic.Int32
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				n := requests.Add(1)
				marker := gjson.GetBytes(raw, "messages.0.content.0.cache_control.type").Str
				want := n == 1 && mode != "not-enabled" && mode != "wrong-endpoint" && mode != "prefix-changed" && mode != "auxiliary"
				if (marker == "ephemeral") != want {
					t.Errorf("marker=%q want=%v", marker, want)
				}
				switch mode {
				case "unrelated":
					w.WriteHeader(400)
					fmt.Fprint(w, `{"error":{"message":"invalid model"}}`)
				case "auth":
					w.WriteHeader(403)
					fmt.Fprint(w, cacheRefusal)
				case "cancel":
					cancel()
				case "output", "usage":
					w.Header().Set("Content-Type", "text/event-stream")
					if mode == "usage" {
						fmt.Fprintln(w, `data: {"choices":[],"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}}`)
					} else {
						fmt.Fprintln(w, `data: {"choices":[{"delta":{"role":"assistant","content":"private partial"}}]}`)
					}
					fmt.Fprintf(w, "\ndata: %s\n\n", cacheRefusal)
				default:
					w.WriteHeader(422)
					fmt.Fprint(w, cacheRefusal)
				}
			}))
			defer server.Close()
			endpoint := server.URL
			if mode == "not-enabled" {
				endpoint = ""
			}
			if mode == "wrong-endpoint" {
				endpoint += "/other"
			}
			t.Setenv("DEERFLOW_MODEL_CACHE_CONTROL_ENDPOINTS", endpoint)
			m := testMeteredModel(t, testStreamModel(t, server.URL, harness.ModelAPIChatCompletions, "exclusions"))
			if mode == "budget" {
				m.budget.limits.MaxModelCalls = 1
			}
			if mode == "auxiliary" {
				m.nativeEndpoint = false
			}
			if mode == "prefix-changed" {
				m.stablePrefix = "unknown"
			}
			failed := errors.New("storage failure")
			if mode == "storage" {
				m.sink.callback = func(_ context.Context, e harness.RunEvent) error {
					if e.Kind == "usage" {
						return failed
					}
					return nil
				}
			}
			_, err := m.Generate(ctx, []*schema.Message{schema.SystemMessage("fixed text"), schema.UserMessage("x")})
			want := int32(1)
			if mode == "twice" {
				want = 2
			}
			var quota *budgetError
			if err == nil || requests.Load() != want || m.budget.modelCalls != int(want) || m.budget.held != 0 || mode == "storage" && !errors.Is(err, failed) || mode == "budget" && !errors.As(err, &quota) || mode == "cancel" && !errors.Is(err, context.Canceled) {
				t.Fatalf("err=%v calls=%d held=%d", err, requests.Load(), m.budget.held)
			}
		})
	}
}

func TestPromptCacheStableWireSchemas(t *testing.T) {
	for _, api := range []harness.ModelAPI{harness.ModelAPIChatCompletions, harness.ModelAPIResponses} {
		t.Run(string(api), func(t *testing.T) {
			payloads := make(chan []byte, 8)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				payloads <- raw
				if api == harness.ModelAPIResponses {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, responseSuccess)
				} else {
					_ = modelstreamtest.WriteJSON(w, cacheSuccess)
				}
			}))
			defer server.Close()
			t.Setenv("DEERFLOW_MODEL_STABLE_PROMPT", "1")
			t.Setenv("DEERFLOW_MODEL_CACHE_CONTROL_ENDPOINTS", server.URL)
			m := testMeteredModel(t, testStreamModel(t, server.URL, api, "wire"))
			var timing *harness.ModelTiming
			m.sink.callback = func(_ context.Context, e harness.RunEvent) error {
				if e.Timing != nil {
					timing = e.Timing
				}
				return nil
			}
			var previous, prefix string
			for i := 0; i < 6; i++ {
				tools := []*schema.ToolInfo{{Name: "zeta"}, {Name: "alpha", ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
					"b": {Type: schema.String, Required: true}, "a": {Type: schema.String, Required: true}, "c": {Type: schema.String, Required: true},
				})}}
				if i%2 == 1 {
					slices.Reverse(tools)
				}
				first := tools[0].Name
				dynamic := fmt.Sprintf("\nupdated skill and private memory %d", i)
				instruction, stable := agentInstruction(t.Context(), "base", dynamic, nil)
				if i > 0 && stable != prefix {
					t.Fatal("unstable prompt prefix")
				}
				prefix = stable
				m.stablePrefix = stable
				input := []*schema.Message{schema.SystemMessage(instruction), schema.UserMessage("first"), schema.AssistantMessage("middle", nil), schema.UserMessage("last")}
				var err error
				if i%2 == 0 {
					_, err = m.Generate(t.Context(), input, model.WithTools(tools))
				} else {
					bound, bindErr := testStreamModel(t, server.URL, api, "wire").WithTools(tools)
					if bindErr != nil {
						t.Fatal(bindErr)
					}
					m.inner = bound
					_, err = m.Generate(t.Context(), input)
				}
				if err != nil {
					t.Fatal(err)
				}
				raw := <-payloads
				definitions := gjson.GetBytes(raw, "tools").Raw
				if definitions == "" || i > 0 && previous != definitions || strings.Index(definitions, "alpha") > strings.Index(definitions, "zeta") || !strings.Contains(definitions, `"required":["a","b","c"]`) {
					t.Fatalf("tools changed: %s vs %s", previous, definitions)
				}
				previous = definitions
				if first != tools[0].Name || input[0].Content != instruction || !strings.Contains(string(raw), strings.TrimSpace(dynamic)) || strings.Index(string(raw), "middle") > strings.LastIndex(string(raw), "last") {
					t.Fatal("stale or mutated history")
				}
				if api == harness.ModelAPIResponses {
					if strings.Contains(string(raw), "cache_control") || timing.CacheHitRatio == nil || *timing.CacheHitRatio != 0 {
						t.Fatalf("Responses protocol or explicit zero lost: %+v", timing)
					}
				} else if gjson.GetBytes(raw, "messages.0.content.0.text").Str != prefix {
					t.Fatal("dynamic text reached stable part")
				}
			}
		})
	}
}

func TestPromptCacheRejectionScope(t *testing.T) {
	for _, raw := range []string{
		`{"error":{"message":"unknown cache_control_status"}}`,
		`{"error":{"param":"other","message":"unsupported other, cache_control supported"}}`,
		`{"error":{"message":"cache_control timeout"}}`,
		`{"choices":[{"delta":{"content":"partial"}}],"error":{"message":"unsupported cache_control"}}`,
		`{"usage":{"prompt_tokens":7},"error":{"message":"unsupported cache_control"}}`,
		`{"choices":[{"delta":{"content":"unknown cache_control"}}]}`,
	} {
		if rejectsCacheControl([]byte(raw)) {
			t.Fatalf("wrongly downgraded %s", raw)
		}
	}
	if !rejectsCacheControl([]byte(cacheRefusal)) {
		t.Fatal("recognized rejection ignored")
	}
	a := &modelAttempt{marked: true}
	body := &modelBody{stream: &modelStream{attempt: a}}
	raw := ": ping\r\nevent: error\r\ndata: " + cacheRefusal + "\r\n\r\n"
	var rejected bool
	for i := 0; i < len(raw); i++ {
		if body.frames([]byte{raw[i]}) {
			rejected = true
			break
		}
	}
	if !rejected || a.output.Load() {
		t.Fatal("fragmented first error was lost")
	}
	body = &modelBody{stream: &modelStream{attempt: a}}
	if body.frames([]byte("data: "+strings.Repeat("x", maxControlBytes+1)+"\n\ndata: "+cacheRefusal+"\n\n")) || len(body.buf) > maxControlBytes || !a.output.Load() {
		t.Fatal("large event bypassed progress or body limit")
	}
}

func TestPromptCacheTraceMetrics(t *testing.T) {
	payload := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		payload <- body
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	tracer, err := telemetry.NewTracer(telemetry.Config{Enabled: true, Endpoint: server.URL}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	a := &modelAttempt{number: 2, prefix: "private-prefix"}
	b := &modelBody{stream: &modelStream{attempt: a}}
	b.frames([]byte("data: {\"usage\":{\"prompt_cache_hit_tokens\":25}}\n\n"))
	ctx := context.WithValue(t.Context(), modelAttemptKey{}, a)
	r := &modelReservation{startedAt: time.Now(), budget: &runBudget{}}
	msg := &schema.Message{Content: "private-answer", ReasoningContent: "private-reasoning", ResponseMeta: &schema.ResponseMeta{FinishReason: "private-provider-message", Usage: &schema.TokenUsage{PromptTokens: 100, CompletionTokens: 9}}}
	if err := r.observe(msg); err != nil {
		t.Fatal(err)
	}
	r.firstTokenAt = r.startedAt.Add(80 * time.Millisecond)
	timing := r.timing(ctx, r.startedAt.Add(95*time.Millisecond), "completed")
	if timing.CacheHitRatio == nil || *timing.CacheHitRatio != 0.25 || *timing.UncachedTokens != 75 || timing.FinishReason != "other" {
		t.Fatalf("timing=%+v", timing)
	}
	_, span := tracer.StartSpan(ctx, "gen_ai.chat", telemetry.SpanKindClient)
	traceModelTiming(span, timing, 0)
	span.End()
	if err := tracer.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case raw := <-payload:
		text := string(raw)
		for _, name := range []string{"deerflow.model.request_attempt", "deerflow.model.duration_ms", "deerflow.model.first_token_ms", "deerflow.model.stop_reason", "gen_ai.usage.input_tokens", "gen_ai.usage.output_tokens", "gen_ai.usage.cached_tokens", "deerflow.model.uncached_tokens", "deerflow.model.cache_hit_per_mille"} {
			if !strings.Contains(text, name) {
				t.Errorf("missing attribute %s", name)
			}
		}
		if strings.Contains(text, "private-") {
			t.Fatal("raw content in model timing")
		}
	default:
		t.Fatal("no telemetry exported")
	}
}

func TestPromptCacheDisabledAndSchemaData(t *testing.T) {
	t.Setenv("DEERFLOW_MODEL_STABLE_PROMPT", "off")
	got, prefix := agentInstruction(t.Context(), "base", "dynamic", nil)
	if got != "basedynamic"+toolFailureInstruction || prefix != "" {
		t.Fatal("legacy instruction changed")
	}
	var node any
	_ = json.Unmarshal([]byte(`{"properties":{"required":{"type":"array","default":{"required":["z","a"]}},"nested":{"required":["z","a"]}}}`), &node)
	canonicalSchema(node)
	encoded, _ := json.Marshal(node)
	if gjson.GetBytes(encoded, "properties.required.default.required.0").Str != "z" || gjson.GetBytes(encoded, "properties.nested.required.0").Str != "a" {
		t.Fatalf("wrong schema normalization: %s", encoded)
	}
}
