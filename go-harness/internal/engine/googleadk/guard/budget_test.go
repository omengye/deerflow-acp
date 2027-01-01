package guard

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

func TestFinalUsageWithoutCountersSettlesHeldAmount(t *testing.T) {
	for _, tc := range []struct {
		name      string
		counters  *genai.GenerateContentResponseUsageMetadata
		want      int64
		estimated bool
	}{
		{"absent", nil, 37, true},
		{"empty", &genai.GenerateContentResponseUsageMetadata{}, 37, true},
		{"known", &genai.GenerateContentResponseUsageMetadata{PromptTokenCount: 11, CandidatesTokenCount: 7, ThoughtsTokenCount: 2}, 20, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := sqlite.Open(filepath.Join(t.TempDir(), "ledger.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			ledger, err := budget.New(db.DB(), budget.Config{})
			if err != nil {
				t.Fatal(err)
			}
			if err = ledger.CreateRoot(t.Context(), budget.RootSpec{RootBudgetID: "root", RootRunID: "run", SessionID: "session", Limits: harness.DefaultBudgetLimits()}); err != nil {
				t.Fatal(err)
			}
			c := testConfig()
			c.Ledger = ledger
			c.Scope = budget.Scope{RootBudgetID: "root", MemberID: "run", SessionID: "session", AttemptID: "attempt", Fence: 1}
			c.Estimate = func(*model.LLMRequest) (int64, int, error) { return 13, 24, nil }
			if err = ledger.BeginAttempt(t.Context(), c.Scope); err != nil {
				t.Fatal(err)
			}
			var emitted []*harness.Usage
			c.Emit = func(_ context.Context, e harness.RunEvent) error {
				if e.Kind != "usage" || e.SessionID != "session" || e.RunID != "run" {
					return errors.New("unexpected event")
				}
				emitted = append(emitted, e.Usage)
				return nil
			}
			g, err := New(c)
			if err != nil {
				t.Fatal(err)
			}
			ctx := &toolContext{}
			if _, err = g.beforeModel(ctx, &model.LLMRequest{}); err != nil {
				t.Fatal(err)
			}
			if _, err = g.afterModel(ctx, &model.LLMResponse{Partial: true}, nil); err != nil || len(emitted) != 0 {
				t.Fatalf("partial settled %v", err)
			}
			if _, err = g.afterModel(ctx, &model.LLMResponse{FinishReason: genai.FinishReasonStop, Content: genai.NewContentFromText("done", genai.RoleModel), UsageMetadata: tc.counters}, nil); err != nil {
				t.Fatal(err)
			}
			g.finishModel(ctx)
			snap, err := ledger.Snapshot(t.Context(), "root")
			if err != nil || snap.HeldTokens != 0 || snap.SpentTokens != tc.want || snap.ModelCalls != 1 {
				t.Fatalf("incorrect settlement: %+v %v", snap, err)
			}
			if tc.estimated {
				if len(emitted) != 1 || emitted[0] == nil || !emitted[0].Estimated || emitted[0].TotalTokens != tc.want {
					t.Fatalf("wrong usage %v", emitted)
				}
			} else if len(emitted) != 0 {
				t.Fatalf("duplicate provider usage: %v", emitted)
			}
		})
	}
}
