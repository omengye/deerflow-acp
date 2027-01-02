package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/permissionreview"
)

func TestReviewRejectionPreservesFinalHTTPStatus(t *testing.T) {
	for _, tc := range []struct {
		name     string
		api      harness.ModelAPI
		statuses []int
		body     string
	}{
		{"billing", harness.ModelAPIResponses, []int{402}, `{"error":{"message":"private gateway message"}}`},
		{"plain_text", harness.ModelAPIChatCompletions, []int{403}, "private gateway message"},
		{"rate_limit", harness.ModelAPIResponses, []int{429, 429}, `{"error":{"message":"rate limited"}}`},
		{"retry_rejected", harness.ModelAPIChatCompletions, []int{503, 402}, `{"error":{"message":"unavailable"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := int(attempts.Add(1))
				w.WriteHeader(tc.statuses[min(n, len(tc.statuses))-1])
				w.(http.Flusher).Flush()
				// Gateways may deliver status and body in separate packets.
				time.Sleep(10 * time.Millisecond)
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()
			rev, err := NewPermissionReviewer(t.Context(), harness.ModelRoute{
				Provider: "openai", API: tc.api, Model: "judge", APIKey: "fixture", BaseURL: srv.URL + "/v1",
			})
			if err != nil {
				t.Fatal(err)
			}
			ctx := WithReviewAttempt(t.Context(), func(ctx context.Context, text *Text, _ string, in TextRequest) (TextResult, error) {
				out, err := text.Generate(ctx, in)
				var failed *httpFailure
				if ctx.Err() != nil || !errors.As(err, &failed) || stopReason(err) == "cancelled" {
					t.Errorf("lost provider status: %T, stop=%q", err, stopReason(err))
				}
				return out, err
			})
			v, _, called := rev.Review(ctx, permissionreview.Evidence{Goal: "Inspect", Operations: []permissionreview.Operation{{Tool: "execute", Arguments: json.RawMessage(`{}`)}}})
			want := fmt.Sprintf("http_%d", tc.statuses[len(tc.statuses)-1])
			if !called || len(v) != 1 || v[0].Decision != permissionreview.Ask || v[0].Reason != "unavailable" || v[0].Detail != want || int(attempts.Load()) != len(tc.statuses) {
				t.Fatalf("got %+v, attempts=%d, want %s after %d", v, attempts.Load(), want, len(tc.statuses))
			}
		})
	}
}

func TestReviewFailureClassificationAndRetry(t *testing.T) {
	netErr := &transientModelError{cause: harness.ErrModelUnavailable}
	rejection := &httpFailure{status: 503, cause: harness.ErrModelUnavailable}
	ledger := errors.New("private ledger detail")
	for _, tc := range []struct {
		name     string
		failures []error
		want     string
	}{
		{"network-after-rejection", []error{rejection, netErr}, "network_error"},
		{"mixed-ledger", []error{errors.Join(rejection, ledger)}, "provider_error"},
		{"ledger-after-network", []error{netErr, ledger}, "provider_error"},
		{"cancelled", []error{context.Canceled}, "provider_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rev, err := NewPermissionReviewer(t.Context(), harness.ModelRoute{Provider: "openai", Model: "judge", BaseURL: "https://fixture.invalid/v1", APIKey: "fixture"})
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			ctx := WithReviewAttempt(t.Context(), func(context.Context, *Text, string, TextRequest) (TextResult, error) {
				calls++
				return TextResult{}, tc.failures[min(calls, len(tc.failures))-1]
			})
			v, _, called := rev.Review(ctx, permissionreview.Evidence{Goal: "Inspect", Operations: []permissionreview.Operation{{Tool: "execute", Arguments: json.RawMessage(`{}`)}}})
			if !called || len(v) != 1 || v[0].Decision != permissionreview.Ask || v[0].Detail != tc.want || calls != len(tc.failures) {
				t.Fatalf("verdict=%+v calls=%d", v, calls)
			}
		})
	}
}

func TestDiscardedRejectionDoesNotMaskRetryFailure(t *testing.T) {
	att := &llmAttempt{}
	req := httptest.NewRequestWithContext(context.WithValue(t.Context(), llmAttemptKey{}, att), http.MethodPost, "https://fixture.invalid/v1", nil)
	req.Body = nil
	ledger := errors.New("ledger failed")
	l := &thinLLM{base: req.URL, metrics: &Metrics{Retry: func(context.Context, int, int, int, time.Duration) (int, error) { return 0, ledger }}}
	_, err := l.middleware(req, func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 503, Body: http.NoBody}, nil
	})
	if !errors.Is(err, ledger) || att.rejectedStatus != 0 {
		t.Fatalf("discarded status %d, err %v", att.rejectedStatus, err)
	}
}

func writeSSEChatCompletion(w http.ResponseWriter, content, finishReason string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	chunk1, _ := json.Marshal(map[string]any{
		"id": "chatcmpl-1", "object": "chat.completion.chunk", "model": "judge",
		"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "content": content}}},
	})
	chunk2, _ := json.Marshal(map[string]any{
		"id": "chatcmpl-1", "object": "chat.completion.chunk", "model": "judge",
		"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": finishReason}},
		"usage":   map[string]any{"prompt_tokens": 100, "completion_tokens": 20, "total_tokens": 120},
	})
	_, _ = fmt.Fprintf(w, "data: %s\n\ndata: %s\n\ndata: [DONE]\n\n", chunk1, chunk2)
}

func TestNewPermissionReviewerThinkingTuningTokensFinishAndRetry(t *testing.T) {
	for _, tc := range []struct {
		name      string
		param     string
		checkBody func(t *testing.T, body map[string]any)
	}{
		{
			name:  "enable_thinking",
			param: "enable_thinking",
			checkBody: func(t *testing.T, body map[string]any) {
				if v, ok := body["enable_thinking"].(bool); !ok || v {
					t.Fatalf("expected enable_thinking=false, got %#v", body["enable_thinking"])
				}
			},
		},
		{
			name:  "thinking_type",
			param: "thinking_type",
			checkBody: func(t *testing.T, body map[string]any) {
				th, _ := body["thinking"].(map[string]any)
				if th == nil || th["type"] != "disabled" {
					t.Fatalf("expected thinking.type=disabled, got %#v", body["thinking"])
				}
			},
		},
		{
			name:  "reasoning_effort",
			param: "reasoning_effort",
			checkBody: func(t *testing.T, body map[string]any) {
				if body["reasoning_effort"] != "none" {
					t.Fatalf("expected reasoning_effort=none, got %#v", body["reasoning_effort"])
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bodies := make(chan map[string]any, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var gotBody map[string]any
				if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
					t.Error(err)
					return
				}
				select {
				case bodies <- gotBody:
				default:
					t.Error("duplicate review request")
				}
				writeSSEChatCompletion(w, "```json\n[{\"id\":\"1\",\"decision\":\"ALLOW\",\"reason\":\"in_scope\"}]\n```", "end_turn")
			}))
			defer srv.Close()
			route := harness.ModelRoute{Provider: "openai", Model: "judge", APIKey: "fixture", BaseURL: srv.URL + "/v1"}
			rev, err := NewPermissionReviewer(t.Context(), route, harness.ThinkingConfig{Parameter: tc.param})
			if err != nil {
				t.Fatal(err)
			}
			verdicts, _, called := rev.Review(t.Context(), permissionreview.Evidence{
				Goal:       "Inspect workspace",
				Operations: []permissionreview.Operation{{Tool: "execute", Arguments: json.RawMessage(`{"script":"echo ok"}`)}},
			})
			if !called || len(verdicts) != 1 || verdicts[0].Decision != permissionreview.Allow {
				t.Fatalf("unexpected review result: called=%v verdicts=%+v", called, verdicts)
			}
			gotBody := <-bodies
			tc.checkBody(t, gotBody)
			if maxTok, _ := gotBody["max_tokens"].(float64); maxTok != 4096 {
				if maxComp, _ := gotBody["max_completion_tokens"].(float64); maxComp != 4096 {
					t.Fatalf("expected 4096 token cap, got max_tokens=%v max_completion_tokens=%v", gotBody["max_tokens"], gotBody["max_completion_tokens"])
				}
			}
		})
	}

	t.Run("accepts_uppercase_STOP_and_detects_length_truncation", func(t *testing.T) {
		var truncate atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			finish := "STOP"
			if truncate.Load() {
				finish = "length"
			}
			writeSSEChatCompletion(w, `[{"id":"1","decision":"ALLOW","reason":"in_scope"}]`, finish)
		}))
		defer srv.Close()
		route := harness.ModelRoute{Provider: "openai", Model: "judge", APIKey: "fixture", BaseURL: srv.URL + "/v1"}
		rev, err := NewPermissionReviewer(t.Context(), route)
		if err != nil {
			t.Fatal(err)
		}
		ev := permissionreview.Evidence{Goal: "Inspect", Operations: []permissionreview.Operation{{Tool: "execute", Arguments: json.RawMessage(`{}`)}}}
		v, _, called := rev.Review(t.Context(), ev)
		if !called || v[0].Decision != permissionreview.Allow {
			t.Fatalf("STOP finish reason rejected: %+v", v)
		}
		truncate.Store(true)
		v, _, called = rev.Review(t.Context(), ev)
		if !called || v[0].Decision != permissionreview.Ask || v[0].Reason != "unavailable" || v[0].Detail != "finish_reason_length" {
			t.Fatalf("length truncation detail wrong: %+v", v)
		}
	})

	t.Run("retries_once_on_transient_503_and_does_not_retry_malformed_json", func(t *testing.T) {
		var attempts atomic.Int32
		var malformed atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := attempts.Add(1)
			if !malformed.Load() && n == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"message":"temporarily unavailable"}}`))
				return
			}
			if malformed.Load() {
				writeSSEChatCompletion(w, `not-json`, "stop")
				return
			}
			writeSSEChatCompletion(w, `[{"id":"1","decision":"ALLOW","reason":"in_scope"}]`, "stop")
		}))
		defer srv.Close()
		route := harness.ModelRoute{Provider: "openai", Model: "judge", APIKey: "fixture", BaseURL: srv.URL + "/v1"}
		rev, err := NewPermissionReviewer(t.Context(), route)
		if err != nil {
			t.Fatal(err)
		}
		ev := permissionreview.Evidence{Goal: "Inspect", Operations: []permissionreview.Operation{{Tool: "execute", Arguments: json.RawMessage(`{}`)}}}
		v, _, called := rev.Review(t.Context(), ev)
		if !called || v[0].Decision != permissionreview.Allow || attempts.Load() != 2 {
			t.Fatalf("transient retry failed: attempts=%d v=%+v", attempts.Load(), v)
		}
		attempts.Store(0)
		malformed.Store(true)
		v, _, called = rev.Review(context.Background(), ev)
		if !called || v[0].Decision != permissionreview.Ask || v[0].Reason != "invalid_response" || attempts.Load() != 1 {
			t.Fatalf("malformed json should not retry: attempts=%d v=%+v", attempts.Load(), v)
		}
	})
}
