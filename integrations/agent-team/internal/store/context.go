package store

import (
	"context"
	"database/sql"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

// SharedContext is what a member of a task sees about its team: the goal,
// the current roster and the user's review brief for the task of root.
func (s *Store) SharedContext(ctx context.Context, teamID, root string) (team.Context, error) {
	t, err := teamTx(ctx, s.db, teamID)
	if err != nil {
		return team.Context{}, err
	}
	sc, err := s.Scope(ctx, root)
	members := sc.Roster
	if err == nil && sc.Member.TeamID != teamID {
		return team.Context{}, ErrNotFound
	}
	if err != nil {
		return team.Context{}, err
	}
	p, err := policyTx(ctx, s.db, root)
	if err != nil {
		return team.Context{}, err
	}
	return team.SharedContext(t, members, p.Brief)
}

// checkBudgetTx keeps the goal and roster within the shared context budget.
func checkBudgetTx(ctx context.Context, tx *sql.Tx, teamID string) error {
	t, err := teamTx(ctx, tx, teamID)
	if err != nil {
		return err
	}
	members, err := membersTx(ctx, tx, teamID)
	if err != nil {
		return err
	}
	_, err = team.SharedContext(t, members, nil)
	return err
}
