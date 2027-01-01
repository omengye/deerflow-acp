package host

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	durablebudget "github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
)

func durableFixture(t *testing.T, id string, limits harness.BudgetLimits) (*sqlite.Store, *durablebudget.Ledger, harness.RunRequest, durablebudget.Scope) {
	t.Helper()
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	l, err := durablebudget.New(store.DB(), durablebudget.Config{})
	if err != nil {
		t.Fatal(err)
	}
	req := request(id)
	req.RootBudgetID = req.RunID
	s := durablebudget.Scope{RootBudgetID: req.RootBudgetID, MemberID: req.RunID, SessionID: req.Session.ID, AttemptID: id + "/1", Fence: 1}
	if err = l.CreateRoot(context.Background(), durablebudget.RootSpec{RootBudgetID: s.RootBudgetID, RootRunID: s.MemberID, SessionID: s.SessionID, Limits: limits}); err != nil {
		t.Fatal(err)
	}
	if err = l.BeginAttempt(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	return store, l, req, s
}
func request(id string) harness.RunRequest {
	return harness.RunRequest{Session: harness.Session{ID: "test-session", Mode: "default"}, RunID: id, InputID: "input-" + id, Input: []harness.Content{{Type: "text", Text: "hello"}}}
}
func TestDurableBudgetRejectsMissingOrDifferentScope(t *testing.T) {
	_, l, req, scope := durableFixture(t, "scope", harness.BudgetLimits{MaxModelCalls: 2})
	e := &Engine{config: Config{BudgetLedger: l}}
	if _, err := e.newBudget(t.Context(), req); !errors.Is(err, durablebudget.ErrScope) {
		t.Fatalf("missing scope: %v", err)
	}
	req.RunID = "wrong"
	if _, err := e.newBudget(durablebudget.WithScope(t.Context(), scope), req); !errors.Is(err, durablebudget.ErrScope) {
		t.Fatalf("wrong scope: %v", err)
	}
}
func newFixtureHost(t *testing.T, c Config) *Engine {
	t.Helper()
	e, err := New(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	return e
}
