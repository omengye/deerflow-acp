package guard

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/provider"
	"github.com/omengye/deerflow-acp/go-harness/internal/permissionreview"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
	"google.golang.org/adk/v2/model"
)

func TestPermissionReviewAttemptAccounting(t *testing.T) {
	for _, tc := range []string{"retry", "cancellation", "missing_usage", "emit_failure", "settle_failure"} {
		t.Run(tc, func(t *testing.T) {
			db, err := sqlite.Open(filepath.Join(t.TempDir(), "ledger.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			cfg := testConfig()
			cfg.Ledger, err = budget.New(db.DB(), budget.Config{})
			if err != nil {
				t.Fatal(err)
			}
			cfg.Scope = budget.Scope{RootBudgetID: "root", MemberID: "run", SessionID: "session", AttemptID: "attempt", Fence: 1}
			if err := cfg.Ledger.CreateRoot(t.Context(), budget.RootSpec{RootBudgetID: "root", RootRunID: "run", SessionID: "session", Limits: harness.BudgetLimits{MaxModelCalls: 2}}); err != nil {
				t.Fatal(err)
			}
			if err := cfg.Ledger.BeginAttempt(t.Context(), cfg.Scope); err != nil {
				t.Fatal(err)
			}
			if tc == "settle_failure" {
				if _, err := db.DB().Exec(`CREATE TRIGGER fail_settle BEFORE UPDATE OF state ON budget_reservations WHEN NEW.state='settled' BEGIN SELECT RAISE(ABORT,'ledger write failed'); END`); err != nil {
					t.Fatal(err)
				}
			}
			var calls atomic.Int32
			work, cancel := context.WithCancel(t.Context())
			defer cancel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				if tc == "cancellation" {
					cancel()
					return
				}
				if n == 1 && tc != "missing_usage" {
					http.Error(w, "unavailable", http.StatusServiceUnavailable)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				tail := `,"usage":{"prompt_tokens":15,"completion_tokens":5,"total_tokens":20}`
				if tc == "missing_usage" {
					tail = ""
				}
				fmt.Fprintf(w, `data: {"choices":[{"index":0,"delta":{"role":"assistant","content":"[]"},"finish_reason":"stop"}]%s}`+"\n\ndata: [DONE]\n\n", tail)
			}))
			defer server.Close()
			rev, err := provider.NewPermissionReviewer(work, harness.ModelRoute{Provider: "openai", Model: "review", APIKey: "fixture", BaseURL: server.URL + "/v1"})
			if err != nil {
				t.Fatal(err)
			}
			var timings []*harness.ModelTiming
			var usages []*harness.Usage
			cfg.Emit = func(ctx context.Context, e harness.RunEvent) error {
				if ctx.Err() != nil || e.RunID != "run" || e.SessionID != "session" {
					t.Fatalf("invalid cleanup context or identity: %v %+v", ctx.Err(), e)
				}
				if tc == "emit_failure" {
					return errors.New("audit sink unavailable")
				}
				switch e.Kind {
				case "model_timing":
					timings = append(timings, e.Timing)
				case "usage":
					usages = append(usages, e.Usage)
				default:
					t.Fatalf("unexpected event %s", e.Kind)
				}
				return nil
			}
			cfg.Estimate = func(*model.LLMRequest) (int64, int, error) {
				t.Fatal("review reused the conversation estimator")
				return 0, 0, nil
			}
			cfg.Authorize = func(ctx context.Context, _ harness.PermissionRequest) (harness.PermissionDecision, error) {
				// Model errors normally fall back to asking for approval.
				verdicts, _, _ := rev.Review(ctx, permissionreview.Evidence{Goal: "inspect", Operations: []permissionreview.Operation{{Tool: "execute"}}})
				if len(verdicts) != 1 || verdicts[0].Decision != permissionreview.Ask {
					t.Fatalf("unexpected verdict: %+v", verdicts)
				}
				return harness.RejectOnce, nil
			}
			g, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = g.authorize(work, harness.PermissionRequest{})
			snap, err := cfg.Ledger.Snapshot(t.Context(), "root")
			if err != nil {
				t.Fatal(err)
			}
			want := int64(1)
			if tc == "retry" {
				want = 2
			}
			if int64(snap.ModelCalls) != want || int64(calls.Load()) != want {
				t.Fatalf("calls=%d snapshot=%+v", calls.Load(), snap)
			}
			if tc == "emit_failure" || tc == "settle_failure" {
				var p *budget.PersistenceError
				if !errors.As(g.Err(), &p) || (snap.HeldTokens > 0) != (tc == "settle_failure") {
					t.Fatalf("lost accounting failure: %+v %v", snap, g.Err())
				}
				return
			}
			if g.Err() != nil || snap.HeldTokens != 0 || len(usages) != int(want) || len(timings) != int(want) {
				t.Fatalf("snapshot=%+v timings=%d usage=%d err=%v", snap, len(timings), len(usages), g.Err())
			}
			for i, timing := range timings {
				if timing.Purpose != "permission_review" || timing.RootBudgetID != "root" || timing.AttemptID != "attempt" || timing.Estimated != (i == 0) {
					t.Fatalf("timing=%+v", timing)
				}
			}
			if !usages[0].Estimated || usages[0].TotalTokens <= 4096 || snap.SpentTokens != usages[0].TotalTokens+(want-1)*20 {
				t.Fatalf("usage=%+v snapshot=%+v", usages[0], snap)
			}
		})
	}
}
