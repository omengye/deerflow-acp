package guard

import (
	"cmp"
	"slices"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
)

// KeepTaskWait carries a host-validated dependency into this checkpoint. The
// native address is the original ADK long-running function call identifier.
func (g *Guard) KeepTaskWait(w interaction.TaskWait) error {
	if w.TaskID == "" || w.AfterVersion < 1 || w.CallID == "" || w.SessionID != g.cfg.SessionID || w.RunID != g.cfg.RunID || w.RootBudgetID == "" {
		return g.fail(harness.ErrTaskOriginConflict)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, old := range g.waits {
		if old.NativeInterruptID == w.CallID {
			g.err = harness.ErrExecutionConflict
			return g.err
		}
	}
	g.waits = append(g.waits, interaction.TaskWaitBinding{NativeInterruptID: w.CallID, Wait: w})
	return nil
}

func (g *Guard) TaskWaits() []interaction.TaskWaitBinding {
	g.mu.Lock()
	defer g.mu.Unlock()
	result := slices.Clone(g.waits)
	slices.SortFunc(result, func(a, b interaction.TaskWaitBinding) int {
		return cmp.Compare(a.NativeInterruptID, b.NativeInterruptID)
	})
	return result
}
