package deerflow

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/modelstreamtest"
)

// Without an output cap or provider counters, the reservation remains charged.
// Exercise the default route as well as the explicit ADK configuration.
func TestMemoryExtractionWithoutProviderCountersOrOutputCap(t *testing.T) {
	for _, engine := range []string{"", EngineADK} {
		for _, scope := range []harness.MemoryScope{harness.MemoryGlobal, harness.MemorySession} {
			t.Run("route_"+engine+"_"+string(scope), func(t *testing.T) {
				var calls atomic.Int32
				server := httptest.NewServer(modelstreamtest.RequireStreaming(t, func(w http.ResponseWriter, _ *http.Request) {
					calls.Add(1)
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, "data: {\"id\":\"main\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
				}))
				defer server.Close()
				limits := harness.BudgetLimits{MaxModelCalls: 3, MaxTokens: 20000}
				cfg := Config{NewSessionEngine: engine, DataDir: t.TempDir(), Provider: "openai", Model: "fixture", APIKey: "fixture", BaseURL: server.URL + "/v1", Budget: &limits, MemoryExtraction: true, MemoryScope: scope}
				if scope == harness.MemorySession {
					cfg.MemoryMode = "middleware"
				}
				ctx := t.Context()
				c, err := Open(ctx, cfg)
				if err != nil {
					t.Fatal(err)
				}
				defer c.Close()
				x, err := c.NewSession(ctx, t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				var usage []harness.Usage
				run, err := c.Run(ctx, x.ID, []harness.Content{{Type: "text", Text: "From now on, please answer concisely in Chinese"}}, func(_ context.Context, e harness.RunEvent) error {
					if e.Kind == "usage" && e.Usage != nil {
						usage = append(usage, *e.Usage)
					}
					return nil
				}, nil)
				if err != nil || run.StopReason != "end_turn" || calls.Load() != 1 || len(usage) != 1 || !usage[0].Estimated || usage[0].TotalTokens != limits.MaxTokens {
					t.Fatalf("run=%+v calls=%d usage=%+v err=%v", run, calls.Load(), usage, err)
				}
				for _, selected := range []harness.MemoryScope{scope, harness.MemoryWorkspace} {
					page, err := c.MemoryFacts(ctx, x.ID, selected, "", 10)
					if err != nil || len(page.Facts) != 0 {
						t.Fatalf("scope=%s facts=%+v err=%v", selected, page, err)
					}
				}
			})
		}
	}
}
