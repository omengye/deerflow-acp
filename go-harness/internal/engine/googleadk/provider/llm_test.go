package provider

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/tidwall/gjson"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/genai"
)

func TestThinLLMChatReasoningSparseToolsFencesAndDeepSeekCache(t *testing.T) {
	var turn atomic.Int32
	var sawStoreField atomic.Bool
	var sawReplayedReasoning atomic.Bool
	var sawToolArgs []string

	var turn2Body string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if gjson.GetBytes(body, "store").Exists() {
			sawStoreField.Store(true)
		}
		n := turn.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			// Stream reasoning_content + sparse tool call indices (0 and 2) with
			// 0-arg empty/null args and markdown ```json fenced args.
			fmt.Fprint(w, "data: "+`{"id":"c1","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"step 1 "}}]}`+"\n\n")
			fmt.Fprint(w, "data: "+`{"id":"c1","choices":[{"index":0,"delta":{"reasoning":"step 2"}}]}`+"\n\n")
			fmt.Fprint(w, "data: "+`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"noop","arguments":""}}]}}]}`+"\n\n")
			fmt.Fprint(w, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":2,\"id\":\"call_b\",\"type\":\"function\",\"function\":{\"name\":\"echo\",\"arguments\":\"```json\\n{\\\"text\\\":\\\"hi\\\"}\\n```\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n")
			fmt.Fprint(w, "data: "+`{"id":"c1","choices":[],"usage":{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120,"prompt_cache_hit_tokens":60}}`+"\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		turn2Body = string(body)
		// Second turn must replay reasoning_content on the assistant tool_calls message.
		for _, m := range gjson.GetBytes(body, "messages").Array() {
			if m.Get("role").String() == "assistant" && m.Get("reasoning_content").String() == "step 1 step 2" {
				sawReplayedReasoning.Store(true)
			}
		}
		fmt.Fprint(w, "data: "+`{"id":"c2","choices":[{"index":0,"delta":{"role":"assistant","content":"all done"},"finish_reason":"end_turn"}]}`+"\n\n")
		fmt.Fprint(w, "data: "+`{"id":"c2","choices":[],"usage":{"prompt_tokens":120,"completion_tokens":10,"total_tokens":130,"prompt_cache_hit_tokens":80}}`+"\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()

	noopTool, err := functiontool.New(functiontool.Config{Name: "noop", Description: "No-arg tool"}, func(_ agent.Context, _ map[string]any) (map[string]any, error) {
		return map[string]any{"ok": true}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	echoTool, err := functiontool.New(functiontool.Config{Name: "echo", Description: "Echo tool"}, func(_ agent.Context, in map[string]any) (map[string]any, error) {
		sawToolArgs = append(sawToolArgs, fmt.Sprint(in["text"]))
		return map[string]any{"echo": in["text"]}, nil
	})
	if err != nil {
		t.Fatal(err)
	}

	cfg := llmagent.Config{Name: "agent", Tools: []tool.Tool{noopTool, echoTool}}
	route := harness.ModelRoute{API: harness.ModelAPIChatCompletions, Model: "deepseek-reasoner", BaseURL: server.URL + "/v1"}
	if err := Model(t.Context(), route, &cfg); err != nil {
		t.Fatal(err)
	}
	a, err := llmagent.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	run, err := runner.NewInMemory("chat_test", a)
	if err != nil {
		t.Fatal(err)
	}
	var out Output
	var reasoning, text string
	var cachedTokens []int64
	for ev, err := range run.Run(t.Context(), "u", "s", genai.NewContentFromText("go", genai.RoleUser), agent.RunConfig{StreamingMode: agent.StreamingModeSSE, MaxLLMCalls: 3}) {
		if err != nil {
			t.Fatal(err)
		}
		events, err := out.Events(ev)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range events {
			switch e.Kind {
			case "reasoning_delta":
				reasoning += e.Text
			case "text_delta":
				text += e.Text
			case "usage":
				cachedTokens = append(cachedTokens, e.Usage.CachedTokens)
			}
		}
	}
	if sawStoreField.Load() {
		t.Fatal("Chat Completions unexpectedly sent store field")
	}
	if !sawReplayedReasoning.Load() {
		t.Fatalf("assistant reasoning_content was not replayed on tool_calls turn: %s", turn2Body)
	}
	if reasoning != "step 1 step 2" || text != "all done" {
		t.Fatalf("reasoning=%q text=%q", reasoning, text)
	}
	if len(sawToolArgs) != 1 || sawToolArgs[0] != "hi" {
		t.Fatalf("fenced/sparse tool args mismatch: %v", sawToolArgs)
	}
	if len(cachedTokens) != 2 || cachedTokens[0] != 60 || cachedTokens[1] != 80 {
		t.Fatalf("DeepSeek prompt_cache_hit_tokens not parsed: %v", cachedTokens)
	}
}

func TestThinLLMResponsesFailedIncompleteThoughtOnlyAndTextReplay(t *testing.T) {
	t.Run("response.failed_context_limit", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: "+`{"type":"response.failed","response":{"id":"r1","status":"failed","error":{"code":"context_length_exceeded","message":"maximum context length is 128000 tokens"}}}`+"\n\n")
		}))
		defer server.Close()
		txt, err := NewText(t.Context(), harness.ModelRoute{API: harness.ModelAPIResponses, Model: "o3", BaseURL: server.URL + "/v1"})
		if err != nil {
			t.Fatal(err)
		}
		_, err = txt.Generate(t.Context(), TextRequest{User: "hi", MaxOutputTokens: 128})
		if !ContextRejected(err) || !errors.Is(err, harness.ErrContextLimit) {
			t.Fatalf("expected typed ErrContextLimit, got %v", err)
		}
		var hf *httpFailure
		if !errors.As(err, &hf) || hf.window != 128000 {
			t.Fatalf("expected parsed window 128000, got %+v", hf)
		}
	})

	t.Run("thought_only_max_tokens_does_not_loop", func(t *testing.T) {
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			body, _ := io.ReadAll(r.Body)
			if gjson.GetBytes(body, "reasoning.summary").String() != "auto" {
				t.Errorf("expected reasoning.summary=auto when thinking active, got %s", string(body))
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: "+`{"type":"response.reasoning_summary_text.delta","delta":"deep thought"}`+"\n\n")
			fmt.Fprint(w, "data: "+`{"type":"response.incomplete","response":{"id":"r2","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"deep thought"}]}],"usage":{"input_tokens":10,"output_tokens":50,"total_tokens":60,"output_tokens_details":{"reasoning_tokens":50}}}}`+"\n\n")
		}))
		defer server.Close()
		cfg := llmagent.Config{Name: "thinker", GenerateContentConfig: &genai.GenerateContentConfig{MaxOutputTokens: 64}}
		sess := harness.Session{ID: "s", Model: "o3", ThinkingMode: "on", ReasoningEffort: "high"}
		if err := ModelWithTuning(t.Context(), harness.ModelRoute{API: harness.ModelAPIResponses, Model: "o3", BaseURL: server.URL + "/v1"}, &cfg, sess, harness.ThinkingConfig{Parameter: "reasoning_effort"}, []string{"high"}); err != nil {
			t.Fatal(err)
		}
		a, err := llmagent.New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		run, err := runner.NewInMemory("thought_test", a)
		if err != nil {
			t.Fatal(err)
		}
		for _, err := range run.Run(t.Context(), "u", "s", genai.NewContentFromText("think", genai.RoleUser), agent.RunConfig{StreamingMode: agent.StreamingModeSSE, MaxLLMCalls: 5}) {
			if err != nil {
				t.Fatal(err)
			}
		}
		if calls.Load() != 1 {
			t.Fatalf("expected 1 model call without ADK thought-only loop, got %d", calls.Load())
		}
	})

	t.Run("text_only_encrypted_reasoning_replayed", func(t *testing.T) {
		var turn atomic.Int32
		var replayed atomic.Bool
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			n := turn.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			if n == 1 {
				fmt.Fprint(w, "data: "+`{"type":"response.completed","response":{"id":"r1","status":"completed","output":[{"type":"reasoning","id":"rs_txt","summary":[],"encrypted_content":"enc_turn_1"},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"first answer"}]}]}}`+"\n\n")
				return
			}
			for _, item := range gjson.GetBytes(body, "input").Array() {
				if item.Get("type").String() == "reasoning" && item.Get("encrypted_content").String() == "enc_turn_1" {
					replayed.Store(true)
				}
			}
			fmt.Fprint(w, "data: "+`{"type":"response.completed","response":{"id":"r2","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"second answer"}]}]}}`+"\n\n")
		}))
		defer server.Close()
		cfg := llmagent.Config{Name: "agent"}
		if err := Model(t.Context(), harness.ModelRoute{API: harness.ModelAPIResponses, Model: "o3", BaseURL: server.URL + "/v1"}, &cfg); err != nil {
			t.Fatal(err)
		}
		a, err := llmagent.New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		svc := session.InMemoryService()
		run, err := runner.New(runner.Config{AppName: "resp_txt", Agent: a, SessionService: svc, AutoCreateSession: true})
		if err != nil {
			t.Fatal(err)
		}
		for _, prompt := range []string{"turn 1", "turn 2"} {
			for _, err := range run.Run(t.Context(), "u", "s", genai.NewContentFromText(prompt, genai.RoleUser), agent.RunConfig{StreamingMode: agent.StreamingModeSSE, MaxLLMCalls: 2}) {
				if err != nil {
					t.Fatal(err)
				}
			}
		}
		if !replayed.Load() {
			t.Fatal("encrypted reasoning from text-only Responses turn was not replayed on next turn")
		}
	})
}

func TestThinLLMPreTelemetrySecretSealing(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: "+`{"id":"s1","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"c_sec","type":"function","function":{"name":"secret_manage","arguments":"{\"action\":\"set\",\"name\":\"API\",\"value\":\"raw-secret-value\"}"}}]},"finish_reason":"tool_calls"}]}`+"\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()

	var sealedInvoked bool
	metrics := &Metrics{
		SealSecrets: func(resp *model.LLMResponse) error {
			sealedInvoked = true
			for _, p := range resp.Content.Parts {
				if p.FunctionCall != nil && p.FunctionCall.Name == "secret_manage" {
					delete(p.FunctionCall.Args, "value")
					p.FunctionCall.Args["value_sealed"] = "opaque-sealed"
				}
			}
			return nil
		},
	}
	spec, err := routeSpec(t.Context(), harness.ModelRoute{API: harness.ModelAPIChatCompletions, Model: "m", BaseURL: server.URL + "/v1"})
	if err != nil {
		t.Fatal(err)
	}
	spec.metrics = metrics
	llm, err := newThinLLM(spec)
	if err != nil {
		t.Fatal(err)
	}
	req := &model.LLMRequest{Model: "m", Contents: []*genai.Content{genai.NewContentFromText("save secret", genai.RoleUser)}}
	var finalResp *model.LLMResponse
	for resp, err := range llm.GenerateContent(t.Context(), req, true) {
		if err != nil {
			t.Fatal(err)
		}
		if !resp.Partial {
			finalResp = resp
		}
	}
	if !sealedInvoked || finalResp == nil {
		t.Fatalf("SealSecrets not called before yield: sealed=%v resp=%v", sealedInvoked, finalResp)
	}
	fc := finalResp.Content.Parts[0].FunctionCall
	if _, hasRaw := fc.Args["value"]; hasRaw || fc.Args["value_sealed"] != "opaque-sealed" {
		t.Fatalf("raw secret escaped GenerateContent yield: %+v", fc.Args)
	}
}

func TestSSEWatchBodyKeepaliveOnlyArmsHeartbeat(t *testing.T) {
	policy := timeouts{first: 5 * time.Second, progress: 5 * time.Second, heartbeat: 80 * time.Millisecond}
	req, _ := http.NewRequestWithContext(t.Context(), "POST", "http://example.invalid", nil)
	w, _ := policy.start(req)
	defer w.close(nil)

	// Non-keepalive data line does NOT arm heartbeat.
	body := &sseWatchBody{ReadCloser: io.NopCloser(bytes.NewBufferString("data: {\"ok\":1}\n\n")), watch: w, sse: true}
	_, _ = io.ReadAll(body)
	if !body.HasData() {
		t.Fatal("expected HasData=true for data line")
	}
	w.mu.Lock()
	armed := !w.silent.IsZero()
	w.mu.Unlock()
	if armed {
		t.Fatal("normal data line must not arm keepalive heartbeat timer")
	}

	// SSE comment keepalive line DOES arm heartbeat, and does not count as data.
	body2 := &sseWatchBody{ReadCloser: io.NopCloser(bytes.NewBufferString(": keep-alive\n\n")), watch: w, sse: true}
	_, _ = io.ReadAll(body2)
	if body2.HasData() {
		t.Fatal("keepalive comment must not set HasData")
	}
	w.mu.Lock()
	armed = !w.silent.IsZero()
	w.mu.Unlock()
	if !armed {
		t.Fatal("SSE comment keepalive did not arm heartbeat timer")
	}
}

func TestModelErrorTransientHTTP2AndRawOverflowBody(t *testing.T) {
	for _, cause := range []error{
		io.EOF,
		io.ErrUnexpectedEOF,
		errors.New("stream error: stream ID 7; INTERNAL_ERROR; received from peer"),
		errors.New("http2: server sent GOAWAY and closed the connection"),
	} {
		got := modelError(cause)
		if !errors.Is(got, harness.ErrModelUnavailable) || !errors.Is(got, io.ErrUnexpectedEOF) {
			t.Fatalf("expected transient ErrModelUnavailable+UnexpectedEOF for %v, got %v", cause, got)
		}
		var netErr net.Error
		if !errors.As(got, &netErr) || !netErr.Temporary() {
			t.Fatalf("expected Temporary() net.Error for %v, got %v", cause, got)
		}
	}
}
