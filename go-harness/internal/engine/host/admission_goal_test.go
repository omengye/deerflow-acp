package host

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	durablebudget "github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

type adkGoalStore struct {
	*testGoalStore
	receipts map[string]harness.ToolReceipt
}

func (s *adkGoalStore) GoalReceipts(context.Context, harness.RunRequest) (map[string]harness.ToolReceipt, error) {
	return s.receipts, nil
}

func TestADKGoalEvidenceAndBudget(t *testing.T) {
	const good = `{"status":"achieved","reason":"read","evidence":["tool:proof"],"checks":[{"id":"c1","passed":true,"evidence":["tool:proof"]}]}`
	for _, tt := range []struct {
		name, verdict, want string
		calls               int
	}{
		{"read_recovered", good, "achieved", 1},
		{"unknown_id", strings.ReplaceAll(good, "tool:proof", "tool:forged"), "missing_evidence", 1},
		{"ambiguity", strings.Replace(good, `"passed":true`, `"passed":false,"passed":true`, 1), "missing_evidence", 1},
		{"denied", good, "needs_user_input", 0},
		{"unmet", `{"status":"goal_not_met_yet","reason":"need evidence","evidence":["answer"],"next":"read another file","checks":[{"id":"c1","passed":false,"evidence":[]}]}`, "goal_not_met_yet", 1},
		{"canceled", good, "", 0},
		{"background", good, "", 0},
		{"budget", good, "", 0},
		{"stale", good, "", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			maxTokens := int64(12000)
			if tt.name == "budget" {
				maxTokens = 1
			}
			_, l, req, scope := durableFixture(t, "goal", harness.BudgetLimits{MaxTokens: maxTokens, MaxModelCalls: 1})
			ctx := durablebudget.WithScope(t.Context(), scope)
			if tt.name == "background" {
				ctx = interaction.WithExecutionHooks(ctx, interaction.ExecutionHooks{InputSource: &interaction.ExecutionInputSource{}})
			}
			svc := session.InMemoryService()
			s, err := svc.Create(ctx, &session.CreateRequest{AppName: "app", UserID: "user", SessionID: req.Session.ID})
			if err != nil {
				t.Fatal(err)
			}
			receipts := map[string]harness.ToolReceipt{
				"initial": {ToolCallID: "initial", ToolName: "read_file", State: harness.ReceiptFailed, AgentRecoverable: true, ArgumentsDigest: "digest"},
				"proof":   {ToolCallID: "proof", ToolName: "read_file", State: harness.ReceiptCompleted, ArgumentsDigest: "digest"},
			}
			if tt.name == "denied" {
				r := receipts["initial"]
				r.FailureCode = "permission"
				receipts["initial"] = r
			}
			store := &adkGoalStore{goalStore(), receipts}
			store.attempt.Goal.Objective = "Review\n- Read the result"
			add := func(inv, author, id, name, text string) {
				ev := session.NewEvent(ctx, inv)
				ev.Author = author
				ev.Content = genai.NewContentFromText(text, genai.RoleModel)
				if id != "" {
					ev.Content = &genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{ID: id, Name: name, Response: map[string]any{"result": text}}}}}
				}
				if err := svc.AppendEvent(ctx, s.Session, ev); err != nil {
					t.Fatal(err)
				}
			}
			add("old", "lead", "proof", "read_file", "PRIVATE-OLD")
			add("now", "lead", "initial", "read_file", "PRIVATE-FAILURE")
			add("now", "child", "proof", "read_file", "PRIVATE-CHILD")
			add("now", "lead", "forged", "read_file", "PRIVATE-NO-RECEIPT")
			add("now", "lead", "proof", "write_file", "PRIVATE-WRONG-TOOL")
			add("now", "lead", "proof", "read_file", "visible preview")
			add("now", "lead", "", "", "final answer")
			var calls atomic.Int32
			url := adkTextFixture(t, func(raw string) string {
				calls.Add(1)
				if strings.Contains(raw, "PRIVATE-") || !strings.Contains(raw, "visible preview") || !strings.Contains(raw, "tool:initial") || !strings.Contains(raw, "tool:proof") {
					t.Errorf("incorrect evaluation evidence %s", raw)
				}
				return tt.verdict
			})
			engine := newFixtureHost(t, Config{GoalStore: store, GoalAutoContinue: true, Model: "fixture", BaseURL: url, BudgetLedger: l})
			a, err := engine.Admit(&req)
			if err != nil {
				t.Fatal(err)
			}
			instruction, evaluate, cleanup, err := engine.ADKGoal(ctx, req, a, nil, svc, "app", "user", req.Session.ID)
			if err != nil {
				t.Fatal(err)
			}
			if tt.name == "background" {
				if evaluate != nil || instruction != "" || cleanup != nil {
					t.Error("background acquired goal")
				}
				return
			}
			if !strings.Contains(instruction, "Review") || evaluate == nil || cleanup == nil {
				t.Fatal("no pinned objective")
			}
			if tt.name == "canceled" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			answer := "final answer"
			if tt.name == "stale" {
				answer = "other answer"
			}
			err = evaluate(ctx, answer)
			cleanupErr := cleanup()
			switch tt.name {
			case "budget":
				if err == nil {
					t.Error("budget bypassed")
				}
			case "canceled":
				if !errors.Is(err, context.Canceled) {
					t.Errorf("cancellation: %v", err)
				}
			case "stale":
				if !errors.Is(err, harness.ErrExecutionConflict) {
					t.Errorf("stale: %v", err)
				}
			default:
				if err != nil || cleanupErr != nil {
					t.Fatalf("evaluate=%v cleanup=%v", err, cleanupErr)
				}
			}
			if tt.want == "" {
				if len(store.evaluations) != 0 {
					t.Errorf("unexpected evaluation %+v", store.evaluations)
				}
			} else if len(store.evaluations) != 1 || store.evaluations[0].Status != tt.want || store.attempt.Continuations != 0 {
				t.Errorf("got %+v want %s", store.evaluations, tt.want)
			}
			snapshot, err := l.Snapshot(t.Context(), scope.RootBudgetID)
			if err != nil || snapshot.ModelCalls != tt.calls || snapshot.HeldTokens != 0 || snapshot.SpentTokens != int64(tt.calls*12) || int(calls.Load()) != tt.calls {
				t.Fatalf("ledger=%+v calls=%d err=%v", snapshot, calls.Load(), err)
			}
		})
	}
}
