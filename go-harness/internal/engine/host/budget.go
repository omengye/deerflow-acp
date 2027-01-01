package host

import (
	"context"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
)

type runBudget struct {
	ledger *budget.Ledger
	scope  budget.Scope
}

func (e *Engine) newBudget(ctx context.Context, req harness.RunRequest) (*runBudget, error) {
	scope, ok := budget.ScopeFromContext(ctx)
	if !ok || scope.RootBudgetID != req.RootBudgetID || scope.MemberID != req.RunID || scope.SessionID != req.Session.ID || e.config.BudgetLedger == nil {
		return nil, budget.ErrScope
	}
	if err := e.config.BudgetLedger.Validate(ctx, scope); err != nil {
		return nil, err
	}
	return &runBudget{e.config.BudgetLedger, scope}, nil
}
func (b *runBudget) canOptionalModelCall(ctx context.Context, minTokens int64) bool {
	snap, err := b.ledger.Snapshot(ctx, b.scope.RootBudgetID)
	return err == nil && canSpend(snap, minTokens)
}
func canSpend(s budget.Snapshot, minTokens int64) bool {
	return s.BlockedReason == "" && (s.Limits.Timeout == 0 || s.Limits.Timeout-s.Elapsed >= 5*time.Second) && (s.Limits.MaxModelCalls == 0 || s.ModelCalls < s.Limits.MaxModelCalls) && (s.Limits.MaxTokens == 0 || s.Limits.MaxTokens-s.SpentTokens-s.HeldTokens >= minTokens)
}
