package eino

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	openaiapi "github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/modelstreamtest"
)

func TestWindowHTTPBoundary(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(modelstreamtest.RequireStreaming(t, func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":{"message":"This model's maximum context length is 8,192 tokens. You requested 24000 tokens.","type":"invalid_request_error","code":"context_length_exceeded"}}`)
			return
		}
		_ = modelstreamtest.WriteJSON(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1211,"completion_tokens":1,"total_tokens":1212}}`)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	chat, err := newModel(ctx, Config{Provider: "openai-compatible", Model: "fixture", BaseURL: server.URL, APIKey: "fixture"}, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	store := &windowFixture{}
	engine := Engine{config: Config{WindowStore: store}}
	snap := ModelCatalog{Provider: "test", BaseURL: server.URL, ContextWindows: map[string]int{"fixture": 131072}}
	_, observation := engine.effectiveWindow(ctx, snap, "fixture")
	m := &trackedModel{inner: chat, nativeEndpoint: true, io: newRunIO(ctx), budget: &runBudget{limits: harness.BudgetLimits{MaxModelCalls: 2}}, sink: &eventSink{}, window: observation}
	if _, err = callRateLimitTracked(ctx, m, "stream"); !errors.Is(err, harness.ErrContextLimit) {
		t.Fatal(err)
	}
	answer, err := callRateLimitTracked(ctx, m, "stream")
	m.io.closeAndWait()
	n, _ := engine.effectiveWindow(ctx, snap, "fixture")
	if err != nil || answer != "ok" || n != 8192*85/100 || store.accepted != 1211 || store.rejected != 8192 || calls.Load() != 2 {
		t.Fatalf("err %v window %d store %+v calls %d answer %q", err, n, store, calls.Load(), answer)
	}
}

func TestRetryNotificationClearsOnCancellation(t *testing.T) {
	for _, status := range []int{429, 503} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var updates []harness.ModelRetry
			m := &trackedModel{nativeEndpoint: true, io: newRunIO(ctx), sink: &eventSink{callback: func(_ context.Context, event harness.RunEvent) error {
				if event.Kind == "model_retry" {
					payload, _ := json.Marshal(event)
					if strings.Contains(string(payload), "PRIVATE") {
						t.Fatal("exposed provider details")
					}
					updates = append(updates, *event.ModelRetry)
					cancel()
				}
				return nil
			}}}
			calls := 0
			_, err := retryRejectedModel(ctx, m, func(context.Context) (string, error) {
				calls++
				return "", rejectedRateLimitRequest(&openaiapi.APIError{HTTPStatusCode: status, Message: "PRIVATE"})
			})
			m.io.closeAndWait()
			if !errors.Is(err, context.Canceled) || calls != 1 || len(updates) != 2 || updates[0].StatusCode != status || updates[0].Attempt != 1 || updates[0].RetryAtMs <= time.Now().UnixMilli() || updates[1] != (harness.ModelRetry{}) {
				t.Fatal(err, updates, calls)
			}
		})
	}
}
