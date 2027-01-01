package guard

import (
	"context"
	"errors"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/provider"
)

// WithSkillReview attaches accounting, never a permission or model route.
// The review service selects its configured moderator and evaluator.
func (g *Guard) WithSkillReview(ctx context.Context) context.Context {
	return provider.WithSkillReview(ctx, func(ctx context.Context, text *provider.Text, model string, req provider.TextRequest) (provider.TextResult, error) {
		if err := g.Err(); err != nil {
			return provider.TextResult{}, err
		}
		m := provider.MeteredText{Text: text, Ledger: g.cfg.Ledger, Scope: g.cfg.Scope,
			Model: model, Purpose: "skill_validation", Emit: func(ctx context.Context, e harness.RunEvent) error {
				e.SessionID, e.RunID = g.cfg.SessionID, g.cfg.RunID
				return g.cfg.Emit(ctx, e)
			}}
		answer, err := m.Generate(ctx, req)
		// The review service deliberately sanitizes errors for the model.
		// A broken host ledger must also stop the enclosing run.
		var failure *budget.PersistenceError
		if errors.As(err, &failure) {
			g.fail(failure)
		} else if errors.Is(err, budget.ErrConflict) || errors.Is(err, budget.ErrScope) {
			g.fail(err)
		}
		return answer, err
	})
}
