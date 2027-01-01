package host

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/guard"
	"github.com/omengye/deerflow-acp/go-harness/internal/modelstreamtest"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
	"google.golang.org/adk/v2/model"
)

type reviewReceipts struct{}

func (reviewReceipts) ListToolReceipts(context.Context, string) ([]harness.ToolReceipt, error) {
	return nil, harness.ErrPermissionDenied
}

func TestSkillModelValidatorADKRunAccounting(t *testing.T) {
	runSkillReviewAccounting(t, "success", "emit")
}

func TestSkillModelValidatorPreservesAdmissionStorageFailure(t *testing.T) {
	runSkillReviewAccounting(t, "reserve", "dispatch")
}

func runSkillReviewAccounting(t *testing.T, phases ...string) {
	t.Helper()
	for _, phase := range phases {
		t.Run(phase, func(t *testing.T) {
			ctx := t.Context()
			store, err := sqlite.Open(filepath.Join(t.TempDir(), "review.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			ledger, err := budget.New(store.DB(), budget.Config{})
			if err != nil {
				t.Fatal(err)
			}
			scope := budget.Scope{RootBudgetID: "run", MemberID: "run", SessionID: "session", AttemptID: "attempt", Fence: 1}
			if err = ledger.CreateRoot(ctx, budget.RootSpec{RootBudgetID: "run", RootRunID: "run", SessionID: "session", Limits: harness.BudgetLimits{MaxModelCalls: 2, MaxTokens: 100000}}); err != nil {
				t.Fatal(err)
			}
			if err = ledger.BeginAttempt(ctx, scope); err != nil {
				t.Fatal(err)
			}
			if phase == "reserve" || phase == "dispatch" {
				action := "INSERT ON budget_reservations"
				if phase == "dispatch" {
					action = "UPDATE ON budget_reservations WHEN NEW.state='dispatched'"
				}
				if _, err = store.DB().Exec("CREATE TRIGGER fail_review BEFORE " + action + " BEGIN SELECT RAISE(ABORT,'review-accounting-failed'); END"); err != nil {
					t.Fatal(err)
				}
			}
			var usage, timings int
			g, err := guard.New(guard.Config{AppName: "app", UserID: "user", SessionID: scope.SessionID, RunID: scope.MemberID, Scope: scope, Ledger: ledger, Receipts: reviewReceipts{},
				Authorize: func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
					return "", harness.ErrPermissionDenied
				},
				Estimate: func(*model.LLMRequest) (int64, int, error) { return 0, 0, harness.ErrInvalidInput },
				Emit: func(_ context.Context, e harness.RunEvent) error {
					if phase == "emit" {
						return errors.New("review-event-storage-failure")
					}
					if e.SessionID != scope.SessionID || e.RunID != scope.MemberID {
						t.Fatal("wrong event owner")
					}
					if e.Usage != nil && e.Usage.TotalTokens == 120 {
						usage++
					}
					if e.Timing != nil && e.Timing.Purpose == "skill_validation" {
						timings++
					}
					return nil
				}})
			if err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			server := httptest.NewServer(modelstreamtest.RequireStreaming(t, func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				content := `{"base_version":"base-digest","candidate_version":"candidate-digest","passed":true,"reason":"scoped"}`
				_ = modelstreamtest.WriteCompletion(w, map[string]any{"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": content}, "finish_reason": "stop"}}, "usage": map[string]any{"prompt_tokens": 100, "completion_tokens": 20, "total_tokens": 120}})
			}))
			defer server.Close()
			route := harness.ModelRoute{Model: "review", BaseURL: server.URL, APIKey: "fixture"}
			v, err := NewSkillModelValidator(ctx, harness.SkillModelReviewConfig{Moderation: route, Evaluation: route})
			if err != nil {
				t.Fatal(err)
			}
			ctx = g.WithSkillReview(ctx)
			r, err := v.Validate(ctx, reviewInput())
			if phase != "success" {
				var failure *budget.PersistenceError
				var diagnostic *harness.SkillValidationFailure
				want := int32(0)
				if phase == "emit" {
					want = 1
				}
				if !errors.Is(err, harness.ErrSkillValidation) || !errors.As(err, &diagnostic) || diagnostic.Code != "review_storage_error" || !errors.As(g.Err(), &failure) || calls.Load() != want {
					t.Fatalf("unexpected storage result %v guard=%v calls=%d", err, g.Err(), calls.Load())
				}
				return
			}
			if err != nil || len(r.ModelChecks) != 2 || calls.Load() != 2 || usage != 2 || timings != 2 || g.Err() != nil {
				t.Fatalf("review failed %v guard=%v calls=%d usage=%d timings=%d", err, g.Err(), calls.Load(), usage, timings)
			}
			snap, err := ledger.Snapshot(ctx, scope.RootBudgetID)
			if err != nil || snap.ModelCalls != 2 || snap.HeldTokens != 0 {
				t.Fatal(snap, err)
			}
			if _, err = v.Validate(ctx, reviewInput()); !errors.Is(err, harness.ErrSkillValidation) || calls.Load() != 2 {
				t.Fatal("exhausted parent budget admitted a review", err)
			}
		})
	}
}
