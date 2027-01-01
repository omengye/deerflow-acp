package guard

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/circuitbreaker"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/provider"
	"github.com/omengye/deerflow-acp/go-harness/internal/modelstreamtest"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
	"github.com/tidwall/gjson"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/plugin"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

func TestModelMetricsRealStream(t *testing.T) {
	for _, mode := range []string{"known", "unknown", "partial", "cancel", "rejected", "retry_cancel", "transient", "overflow"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			var calls atomic.Int32
			server := httptest.NewServer(modelstreamtest.RequireStreaming(t, func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				raw, _ := io.ReadAll(r.Body)
				expected := int64(30)
				if n > 1 {
					expected = 15
				}
				if gjson.GetBytes(raw, "max_completion_tokens").Int() != expected || !strings.Contains(string(raw), "test input") {
					t.Errorf("attempt %d: %s", n, raw)
				}
				if n == 1 && (mode == "rejected" || mode == "retry_cancel") {
					http.Error(w, "busy", http.StatusTooManyRequests)
					return
				}
				if n == 1 && mode == "transient" {
					http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
					return
				}
				if mode == "overflow" {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(400)
					fmt.Fprint(w, `{"error":{"message":"This model's maximum context length is 8,192 tokens, secret-data"}}`)
					return
				}
				if mode == "partial" || mode == "cancel" {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, "data: {\"id\":\"fixture\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"partial\"}}]}\n\n")
					w.(http.Flusher).Flush()
					if mode == "cancel" {
						select {
						case <-r.Context().Done():
						case <-time.After(8 * time.Second):
							t.Error("server observed no cancellation")
						}
					}
					return
				}
				data := map[string]any{"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "done"}, "finish_reason": "stop"}}}
				if mode != "unknown" {
					data["usage"] = map[string]any{"prompt_tokens": 8, "completion_tokens": 2, "total_tokens": 10, "prompt_tokens_details": map[string]any{"cached_tokens": 4}}
				}
				if err := modelstreamtest.WriteCompletion(w, data); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			db, err := sqlite.Open(filepath.Join(t.TempDir(), "ledger.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			l, err := budget.New(db.DB(), budget.Config{})
			if err != nil {
				t.Fatal(err)
			}
			c := testConfig()
			c.Ledger = l
			c.Scope = budget.Scope{SessionID: c.SessionID, MemberID: c.RunID, RootBudgetID: "root", AttemptID: "attempt", Fence: 1}
			c.Estimate = func(*model.LLMRequest) (int64, int, error) { return 10, 30, nil }
			c.Metrics = &provider.Metrics{Window: 16000, Threshold: 12000}
			var accepted, rejected atomic.Int64
			c.Metrics.ObserveWindow = func(_ context.Context, n int64, ok bool) {
				if ok {
					accepted.Store(n)
				} else {
					rejected.Store(n)
				}
			}
			if err := l.CreateRoot(ctx, budget.RootSpec{RootBudgetID: "root", SessionID: c.SessionID, RootRunID: c.RunID, Limits: harness.BudgetLimits{MaxTokens: 65, MaxModelCalls: 2}}); err != nil {
				t.Fatal(err)
			}
			if err := l.BeginAttempt(ctx, c.Scope); err != nil {
				t.Fatal(err)
			}
			// The ADK worker emits accounting while the runner's consumer may
			// still project deltas. Serialize both sources as the host sink does.
			var observedMu sync.Mutex
			var observed []harness.RunEvent
			record := func(e harness.RunEvent) {
				observedMu.Lock()
				observed = append(observed, e)
				observedMu.Unlock()
			}
			c.Emit = func(ctx context.Context, e harness.RunEvent) error {
				if e.SessionID != c.SessionID || e.RunID != c.RunID {
					t.Error("bad event owner")
				}
				record(e)
				if e.Kind == "model_retry" && mode == "retry_cancel" {
					cancel()
				}
				return nil
			}
			cfg := llmagent.Config{Name: "lead"}
			if err = provider.ModelWithTuning(ctx, harness.ModelRoute{Model: "test", BaseURL: server.URL}, &cfg, harness.Session{}, harness.ThinkingConfig{}, nil, c.Metrics); err != nil {
				t.Fatal(err)
			}
			root, err := llmagent.New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			g, err := New(c)
			if err != nil {
				t.Fatal(err)
			}
			runCfg := runner.Config{AppName: c.AppName, Agent: root, SessionService: session.InMemoryService(), AutoCreateSession: true}
			runCfg.PluginConfig.Plugins = []*plugin.Plugin{g.Plugin()}
			r, err := runner.New(runCfg)
			if err != nil {
				t.Fatal(err)
			}
			var out provider.Output
			var runErr error
			for event, err := range r.Run(ctx, c.UserID, c.SessionID, genai.NewContentFromText("test input", genai.RoleUser), agent.RunConfig{StreamingMode: agent.StreamingModeSSE}) {
				if err != nil {
					runErr = err
					break
				}
				updates, err := out.Events(event)
				if err != nil {
					runErr = err
					break
				}
				for _, update := range updates {
					if update.Kind == "text_delta" && mode == "cancel" {
						cancel()
					}
					record(update)
				}
			}
			if g.Err() != nil {
				t.Error(g.Err())
			}
			wantCalls := 1
			wantTokens := int64(10)
			wantContext := 1
			switch mode {
			case "unknown", "partial", "cancel", "retry_cancel", "overflow":
				wantTokens = 40
				wantContext = 0
			case "rejected", "transient":
				wantCalls = 2
				wantTokens = 50
			}
			switch mode {
			case "overflow":
				if !errors.Is(runErr, harness.ErrContextLimit) || strings.Contains(runErr.Error(), "secret-data") || rejected.Load() != 8192 {
					t.Errorf("overflow: err=%v rejected=%d", runErr, rejected.Load())
				}
			case "partial":
				if !errors.Is(runErr, harness.ErrModelResponseInvalid) {
					t.Errorf("partial: %v", runErr)
				}
			case "cancel", "retry_cancel":
				if !errors.Is(runErr, context.Canceled) || errors.Is(runErr, harness.ErrModelResponseInvalid) {
					t.Errorf("cancel: %v", runErr)
				}
			default:
				if runErr != nil {
					t.Errorf("run: %v", runErr)
				}
			}
			if wantContext > 0 && accepted.Load() != 8 {
				t.Errorf("wrong accepted window %d", accepted.Load())
			}
			snap, err := l.Snapshot(t.Context(), "root")
			if err != nil || snap.ModelCalls != wantCalls || int(calls.Load()) != wantCalls || snap.HeldTokens != 0 || snap.SpentTokens != wantTokens {
				t.Errorf("server=%d, ledger=%+v, error=%v", calls.Load(), snap, err)
			}
			count := map[string]int{}
			var reported int64
			observedMu.Lock()
			snapshot := append([]harness.RunEvent(nil), observed...)
			observedMu.Unlock()
			for _, event := range snapshot {
				count[event.Kind]++
				switch event.Kind {
				case "usage":
					reported += event.Usage.TotalTokens
				case "model_timing":
					m := event.Timing
					if m.RootBudgetID != "root" || m.AttemptID != "attempt" || m.RequestAttempt != count[event.Kind] || m.StartedAt.IsZero() {
						t.Errorf("wrong timing owner %+v", m)
					}
					if event.Status == "completed" && m.FirstTokenMS == nil {
						t.Error("no first token")
					}
					if mode == "known" && (m.CacheHitRatio == nil || *m.CacheHitRatio != 0.5) {
						t.Errorf("missing cache: %+v", m)
					}
					if mode == "cancel" && m.StopReason != "cancelled" {
						t.Errorf("wrong stop reason %+v", m)
					}
				case "context_usage":
					u := event.ContextUsage
					if u.Used != 10 || u.Size != 16000 || u.CompactionThreshold != 12000 || u.Breakdown == nil || u.Breakdown.History == 0 {
						t.Errorf("wrong context %+v", u)
					}
				}
			}
			if count["usage"] != wantCalls || count["model_timing"] != wantCalls || reported != wantTokens || count["context_usage"] != wantContext {
				t.Errorf("events=%+v, reported=%d", count, reported)
			}
		})
	}
}

func TestModelPreflightLimitAndBreaker(t *testing.T) {
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	l, err := budget.New(db.DB(), budget.Config{})
	if err != nil {
		t.Fatal(err)
	}
	c := testConfig()
	c.Ledger = l
	c.Scope = budget.Scope{SessionID: c.SessionID, MemberID: c.RunID, RootBudgetID: "root", AttemptID: "attempt", Fence: 1}
	if err = l.CreateRoot(t.Context(), budget.RootSpec{RootBudgetID: "root", SessionID: c.SessionID, RootRunID: c.RunID, Limits: harness.BudgetLimits{MaxTokens: 10000}}); err != nil {
		t.Fatal(err)
	}
	if err = l.BeginAttempt(t.Context(), c.Scope); err != nil {
		t.Fatal(err)
	}
	breaker := circuitbreaker.New(circuitbreaker.Config{FailureThreshold: 1, BaseCooldown: time.Minute})
	breaker.RecordFailure("open")
	for _, tc := range []struct {
		key     string
		input   int64
		wantCap int32
		want    error
	}{
		{"closed", -1, 0, budget.ErrScope},
		{"closed", 990, 0, harness.ErrContextLimit},
		{"open", 900, 0, &harness.ProviderCircuitOpenError{}},
		{"closed", 900, 80, nil},
	} {
		c.Metrics = &provider.Metrics{Window: 1000, CircuitKey: tc.key, Model: "fixture", Breaker: breaker}
		c.Estimate = func(*model.LLMRequest) (int64, int, error) { return tc.input, 0, nil }
		g, err := New(c)
		if err != nil {
			t.Fatal(err)
		}
		req := &model.LLMRequest{}
		ctx := &toolContext{}
		_, err = g.beforeModel(ctx, req)
		if tc.key == "open" {
			var opened *harness.ProviderCircuitOpenError
			if !errors.As(err, &opened) {
				t.Errorf("open circuit: %v", err)
			}
			continue
		}
		if !errors.Is(err, tc.want) {
			t.Fatalf("input=%d: %v", tc.input, err)
		}
		if err != nil {
			continue
		}
		if req.Config == nil || req.Config.MaxOutputTokens != tc.wantCap {
			t.Fatalf("expected cap %d, got %+v", tc.wantCap, req.Config)
		}
		_, err = g.afterModel(ctx, &model.LLMResponse{Content: genai.NewContentFromText("ok", genai.RoleModel), FinishReason: genai.FinishReasonStop}, nil)
		if err != nil {
			t.Fatal(err)
		}
	}
	snap, err := l.Snapshot(t.Context(), "root")
	if err != nil || snap.ModelCalls != 1 || snap.HeldTokens != 0 || snap.SpentTokens != 980 {
		t.Fatalf("preflight ledger: %+v %v", snap, err)
	}
}
