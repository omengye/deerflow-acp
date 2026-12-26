package eino

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	durablebudget "github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/modelstreamtest"
	"github.com/tidwall/gjson"
)

var streamAPIs = []harness.ModelAPI{harness.ModelAPIChatCompletions, harness.ModelAPIResponses}

func writeProviderText(w http.ResponseWriter, api harness.ModelAPI, text string) {
	if api == harness.ModelAPIResponses {
		writeResponseAdapterEvent(w, map[string]any{"type": "response.output_text.delta", "delta": text})
	} else {
		writeResponseAdapterEvent(w, map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "content": text}}}})
	}
}

func TestStreamProviderTimeoutsAndCancellation(t *testing.T) {
	for _, api := range streamAPIs {
		for _, mode := range []string{"headers", "heartbeat-only", "lost", "active", "parent", "cancel", "close", "direct-close"} {
			t.Run(string(api)+"/"+mode, func(t *testing.T) {
				t.Parallel()
				ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
				if mode == "parent" {
					cancel()
					ctx, cancel = context.WithTimeout(t.Context(), 150*time.Millisecond)
				}
				defer cancel()
				var calls atomic.Int32
				closed := make(chan struct{}, 2)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					_, _ = io.Copy(io.Discard, r.Body)
					defer func() { closed <- struct{}{} }()
					if mode != "headers" {
						w.Header().Set("Content-Type", "text/event-stream")
						if mode == "lost" || mode == "heartbeat-only" {
							fmt.Fprint(w, ": keepalive\r\n\r\n")
						}
						if mode == "active" || mode == "close" || mode == "direct-close" {
							writeProviderText(w, api, "one")
						}
						w.(http.Flusher).Flush()
					}
					if mode == "cancel" {
						cancel()
					}
					ticker := time.NewTicker(25 * time.Millisecond)
					defer ticker.Stop()
					for {
						select {
						case <-r.Context().Done():
							return
						case <-ticker.C:
							if mode == "heartbeat-only" {
								fmt.Fprint(w, ": ping\n\n")
								w.(http.Flusher).Flush()
							}
						}
					}
				}))
				defer server.Close()
				chat := testStreamModel(t, server.URL, api, "timeouts")
				p := chat.(*outputTokenModel).policy
				p.first, p.progress, p.heartbeat = 500*time.Millisecond, 300*time.Millisecond, 220*time.Millisecond
				if strings.Contains(mode, "close") {
					p.progress = 10 * time.Second
				}
				m := testMeteredModel(t, chat)
				var timing *harness.ModelTiming
				m.sink.callback = func(_ context.Context, e harness.RunEvent) error {
					if e.Timing != nil {
						timing = e.Timing
					}
					return nil
				}
				var err error
				if strings.Contains(mode, "close") {
					streamFn := m.Stream
					if mode == "direct-close" {
						streamFn = chat.Stream
					}
					sr, startErr := streamFn(ctx, []*schema.Message{schema.UserMessage("hello")})
					if startErr != nil {
						t.Fatal(startErr)
					}
					msg, recvErr := sr.Recv()
					sr.Close()
					if recvErr != nil || msg.Content != "one" {
						t.Fatalf("chunk %v error %v", msg, recvErr)
					}
				} else {
					_, err = m.Generate(ctx, []*schema.Message{schema.UserMessage("hello")})
				}
				select {
				case <-closed:
				case <-time.After(2 * time.Second):
					t.Fatal("HTTP request not cancelled")
				}
				m.io.closeAndWait()
				if calls.Load() != 1 || m.budget.held != 0 {
					t.Fatalf("replayed request or leaked reservation: %d/%d", calls.Load(), m.budget.held)
				}
				if strings.Contains(mode, "close") {
					return
				}
				expected := map[string]error{"headers": harness.StopFirstTokenTimeout, "heartbeat-only": harness.StopFirstTokenTimeout, "lost": harness.StopHeartbeatTimeout, "active": harness.StopProgressTimeout, "parent": context.DeadlineExceeded, "cancel": context.Canceled}[mode]
				if !errors.Is(err, expected) || errors.Is(err, harness.ErrModelUnavailable) || circuitBreakerFailure(ctx, err) || retryableModelRateLimit(err) {
					t.Fatalf("got %v want %v", err, expected)
				}
				if timing == nil || timing.StopReason != modelStopReason(expected, false) || (timing.FirstTokenMS != nil) != (mode == "active") {
					t.Fatalf("timing=%+v error=%v", timing, err)
				}
			})
		}
	}
}

func TestStreamProviderStopsWholeToolBatch(t *testing.T) {
	for _, api := range streamAPIs {
		for _, mode := range []string{"tools", "reasoning"} {
			t.Run(string(api)+"/"+mode, func(t *testing.T) {
				var calls atomic.Int32
				closed := make(chan struct{}, 2)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					calls.Add(1)
					w.Header().Set("Content-Type", "text/event-stream")
					if api == harness.ModelAPIChatCompletions {
						fmt.Fprintln(w, `data: {"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"ready","type":"function","function":{"name":"read_workspace","arguments":"{}"}}]}}]}`)
						fmt.Fprintln(w)
						if mode == "tools" {
							fmt.Fprintln(w, `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"loop","type":"function","function":{"name":"read_workspace","arguments":"{\"value\":\""}}]}}]}`)
							fmt.Fprintln(w)
						}
					} else {
						fmt.Fprint(w, `data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"ready","name":"read_workspace","arguments":"{}"}}

`)
					}
					for i := 0; i < 20; i++ {
						delta := strings.Repeat("重复", 512)
						if api == harness.ModelAPIResponses {
							typ := "response.function_call_arguments.delta"
							if mode == "reasoning" {
								typ = "response.reasoning_summary_text.delta"
							}
							writeResponseAdapterEvent(w, map[string]any{"type": typ, "item_id": "loop", "output_index": 1, "delta": delta})
						} else {
							msg := map[string]any{"reasoning_content": delta}
							if mode == "tools" {
								msg = map[string]any{"tool_calls": []any{map[string]any{"index": 1, "function": map[string]any{"arguments": delta}}}}
							}
							writeResponseAdapterEvent(w, map[string]any{"choices": []any{map[string]any{"index": 0, "delta": msg}}})
						}
					}
					// A server which never completes must be cancelled by the streaming guard.
					<-r.Context().Done()
					closed <- struct{}{}
				}))
				defer server.Close()
				target := &recordingTool{}
				limits := harness.BudgetLimits{MaxModelCalls: 3, MaxTokens: 100000}
				_, ledger, req, scope := durableFixture(t, "stream-loop", limits)
				e := newTestEngine(t, Config{Provider: "openai-compatible", BaseURL: server.URL, API: api, APIKey: "fixture", Model: "fixture", Tools: []tool.BaseTool{target}, Budget: limits, BudgetLedger: ledger})
				ctx, cancel := context.WithTimeout(durablebudget.WithScope(t.Context(), scope), 5*time.Second)
				defer cancel()
				result, err := e.Run(ctx, req, nil, allowTool)
				select {
				case <-closed:
				case <-time.After(time.Second):
					t.Fatal("loop left HTTP connection open")
				}
				expected := harness.StopToolInputLoop
				if mode == "reasoning" {
					expected = harness.StopReasoningLoop
				}
				state, readErr := ledger.Snapshot(t.Context(), scope.RootBudgetID)
				if !errors.Is(err, expected) || target.calls.Load() != 0 || calls.Load() != 1 || readErr != nil || state.ModelCalls != 1 || state.ToolCalls != 0 || state.HeldTokens != 0 {
					t.Fatalf("stop=%s err=%v requests=%d tools=%d state=%+v read=%v", result.StopReason, err, calls.Load(), target.calls.Load(), state, readErr)
				}
			})
		}
	}
}

func TestStreamProviderNormalAndConcurrentCalls(t *testing.T) {
	for _, api := range streamAPIs {
		t.Run(string(api), func(t *testing.T) {
			text := strings.Repeat("normal text ", 2500)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, ": ping\n\n")
				if api == harness.ModelAPIResponses {
					writeResponseAdapterEvent(w, map[string]any{"type": "response.reasoning_text.delta", "delta": strings.Repeat("opaque", 900)})
					writeProviderText(w, api, text)
					writeResponseAdapterEvent(w, map[string]any{"type": "response.completed", "response": map[string]any{"output": []any{map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": text}}}}}})
				} else {
					writeProviderText(w, api, text)
					fmt.Fprint(w, "data: [DONE]\n\n")
				}
			}))
			defer server.Close()
			chat := testStreamModel(t, server.URL, api, "normal")
			var wg sync.WaitGroup
			for i := 0; i < 8; i++ {
				wg.Go(func() {
					msg, err := chat.Generate(t.Context(), []*schema.Message{schema.UserMessage("hello")})
					if err != nil || msg.Content != text || msg.ReasoningContent != "" {
						t.Errorf("lost text or leaked opaque data: %v", err)
					}
				})
			}
			wg.Wait()
		})
	}
}

func TestStreamProviderPartialResponsesNeverReplayed(t *testing.T) {
	for _, code := range []string{"rate_limit_exceeded", "context_length_exceeded", "server_error"} {
		t.Run(code, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				writeResponseAdapterEvent(w, map[string]any{"type": "response.function_call_arguments.delta", "item_id": "hidden", "output_index": 0, "delta": "{"})
				writeResponseAdapterEvent(w, map[string]any{"type": "error", "code": code, "message": "fixture"})
			}))
			defer server.Close()
			chat := testStreamModel(t, server.URL, harness.ModelAPIResponses, "late")
			m := testMeteredModel(t, chat)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			_, err := m.Generate(ctx, []*schema.Message{schema.UserMessage("x")})
			if err == nil || errors.Is(err, context.DeadlineExceeded) || calls.Load() != 1 || m.budget.modelCalls != 1 || code == "context_length_exceeded" && !errors.Is(err, errModelOutputStarted) {
				t.Fatalf("late error=%v calls=%d", err, calls.Load())
			}
		})
	}
}

func TestStreamProviderProgressDuringSlowOutput(t *testing.T) {
	for _, api := range streamAPIs {
		t.Run(string(api), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				for _, letter := range []string{"d", "o", "n", "e"} {
					writeProviderText(w, api, letter)
					time.Sleep(100 * time.Millisecond)
				}
				if api == harness.ModelAPIResponses {
					fmt.Fprint(w, responseSuccess)
				} else {
					fmt.Fprint(w, "data: [DONE]\n\n")
				}
			}))
			defer server.Close()
			chat := testStreamModel(t, server.URL, api, "slow")
			p := chat.(*outputTokenModel).policy
			// Connection setup is covered separately. Only the interval
			// between substantive deltas is under test here.
			p.progress = 350 * time.Millisecond
			p.heartbeat = 40 * time.Millisecond // no keepalive observed, so no short timer
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			msg, err := chat.Generate(ctx, []*schema.Message{schema.UserMessage("x")})
			if err != nil || msg.Content != "done" {
				t.Fatalf("got %v %v", msg, err)
			}
		})
	}
}

type watchdogWaitTool struct{ recordingTool }

func (target *watchdogWaitTool) InvokableRun(ctx context.Context, _ string, _ ...tool.Option) (string, error) {
	target.calls.Add(1)
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-time.After(600 * time.Millisecond):
		return "ready", nil
	}
}

func TestStreamProviderWatchdogDoesNotLimitTools(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			_ = modelstreamtest.WriteJSON(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"wait","type":"function","function":{"name":"read_workspace","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`)
		} else {
			_ = modelstreamtest.WriteJSON(w, cacheSuccess)
		}
	}))
	defer server.Close()
	t.Setenv("DEERFLOW_MODEL_FIRST_TOKEN_TIMEOUT", "400ms")
	t.Setenv("DEERFLOW_MODEL_PROGRESS_TIMEOUT", "300ms")
	target := &watchdogWaitTool{}
	e := newTestEngine(t, Config{Provider: "openai-compatible", BaseURL: server.URL, APIKey: "fixture", Model: "fixture", Tools: []tool.BaseTool{target}})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result, err := e.Run(ctx, request("slow-tool"), nil, allowTool)
	if err != nil || result.StopReason != "end_turn" || calls.Load() != 2 || target.calls.Load() != 1 {
		t.Fatalf("result=%+v err=%v requests=%d tools=%d", result, err, calls.Load(), target.calls.Load())
	}
}

func TestPromptCacheDurableAgentBoundary(t *testing.T) {
	for _, mode := range []string{"reserved-output", "whole-budget-held"} {
		t.Run(mode, func(t *testing.T) {
			limits := harness.BudgetLimits{MaxModelCalls: 3, MaxTokens: 100000}
			_, ledger, req, scope := durableFixture(t, "cache-durable", limits)
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				n := calls.Add(1)
				content := gjson.GetBytes(body, "messages.0.content")
				if n == 1 {
					if !strings.HasPrefix(content.Get("0.text").Str, "base-rules") || content.Get("0.cache_control.type").Str != "ephemeral" {
						t.Error("first attempt lacked stable prefix")
					}
					w.WriteHeader(400)
					fmt.Fprint(w, cacheRefusal)
					return
				}
				state, err := ledger.Snapshot(t.Context(), scope.RootBudgetID)
				if err != nil || state.ModelCalls != 2 || state.SpentTokens == 0 || !strings.HasPrefix(content.Str, "base-rules") {
					t.Errorf("retry skipped settlement or changed prefix: %+v %v", state, err)
				}
				_ = modelstreamtest.WriteJSON(w, cacheSuccess)
			}))
			defer server.Close()
			t.Setenv("DEERFLOW_MODEL_CACHE_CONTROL_ENDPOINTS", server.URL)
			cfg := Config{Instruction: "base-rules", Provider: "openai-compatible", BaseURL: server.URL, APIKey: "fixture", Model: "fixture", Budget: limits, BudgetLedger: ledger}
			if mode == "reserved-output" {
				cfg.ModelOutputLimits = map[string]harness.ModelOutputLimits{"fixture": {MaxSupportedOutputTokens: 512}}
			}
			e := newTestEngine(t, cfg)
			ctx, cancel := context.WithTimeout(durablebudget.WithScope(t.Context(), scope), 5*time.Second)
			defer cancel()
			result, err := e.Run(ctx, req, nil, allowTool)
			state, readErr := ledger.Snapshot(t.Context(), scope.RootBudgetID)
			if mode == "whole-budget-held" {
				if err != nil || result.Limit != "tokens" || calls.Load() != 1 || readErr != nil || state.ModelCalls != 1 || state.HeldTokens != 0 || state.SpentTokens != limits.MaxTokens {
					t.Fatalf("should conservatively settle without retry: result=%+v err=%v calls=%d state=%+v read=%v", result, err, calls.Load(), state, readErr)
				}
				return
			}
			if err != nil || result.StopReason != "end_turn" || calls.Load() != 2 || readErr != nil || state.ModelCalls != 2 || state.HeldTokens != 0 || state.SpentTokens <= 108 {
				t.Fatalf("result=%+v err=%v calls=%d state=%+v read=%v", result, err, calls.Load(), state, readErr)
			}
		})
	}
}
