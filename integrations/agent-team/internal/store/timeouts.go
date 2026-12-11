package store

import (
	"context"
	"database/sql"
	"time"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

// An open handoff with an explicit timeout is indexed by its deadline.
// A handoff using the current service default is indexed by its creation time.
// A NULL clock removes the request from both partial indexes.
func handoffClock(created time.Time, minutes int) int64 {
	return created.Add(time.Duration(minutes) * time.Minute).UnixNano()
}

func clearHandoffClock(ctx context.Context, tx *sql.Tx, request string) error {
	_, err := tx.ExecContext(ctx, `UPDATE jobs SET handoff_clock_ns=NULL WHERE id=? AND handoff_clock_ns IS NOT NULL`, request)
	return err
}

type handoffChain struct{ team, root string }

func readChains(rows *sql.Rows) ([]handoffChain, error) {
	defer rows.Close()
	var chains []handoffChain
	for rows.Next() {
		var c handoffChain
		if err := rows.Scan(&c.team, &c.root); err != nil {
			return nil, err
		}
		chains = append(chains, c)
	}
	return chains, rows.Err()
}

func migrateHandoffClocks(tx *sql.Tx) error {
	var exists bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_info('jobs') WHERE name='handoff_clock_ns')`).Scan(&exists); err != nil || exists {
		return err
	}
	if _, err := tx.Exec(`ALTER TABLE jobs ADD COLUMN handoff_clock_ns INTEGER;
		CREATE INDEX handoff_deadline ON jobs(handoff_clock_ns,team_id,root) WHERE handoff_clock_ns IS NOT NULL AND timeout_minutes>0;
		CREATE INDEX handoff_default ON jobs(handoff_clock_ns,team_id,root) WHERE handoff_clock_ns IS NOT NULL AND timeout_minutes=0;`); err != nil {
		return err
	}
	// A finished request can still be waiting for a nested delegation.
	// Rebuild from the live trees once, in the schema upgrade transaction.
	rows, err := tx.Query(`SELECT DISTINCT j.team_id,j.root FROM jobs j JOIN task_policies p ON p.root=j.root
		WHERE p.cancel_requested=0 AND j.status NOT IN ('completed','failed','cancelled')`)
	if err != nil {
		return err
	}
	chains, err := readChains(rows)
	if err != nil {
		return err
	}
	for _, c := range chains {
		_, requests, err := handoffs(context.Background(), tx, c.team, c.root)
		if err != nil {
			return err
		}
		for _, h := range requests {
			if h.requester != "" && h.pending && !h.abandoned() {
				if _, err := tx.Exec(`UPDATE jobs SET handoff_clock_ns=? WHERE id=?`, handoffClock(h.created, h.timeout), h.request); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// Constrain both arms to the partial deadline indexes. SQLite may otherwise
// scan jobs_root to obtain the distinct roots in order.
const dueHandoffChains = `SELECT team_id,root FROM jobs INDEXED BY handoff_deadline
	WHERE handoff_clock_ns IS NOT NULL AND timeout_minutes>0 AND handoff_clock_ns<=?
	UNION SELECT team_id,root FROM jobs INDEXED BY handoff_default
	WHERE handoff_clock_ns IS NOT NULL AND timeout_minutes=0 AND handoff_clock_ns<=?`

// ExpireHandoffs ends the wait for peer requests whose answer is overdue: a
// request still unsettled after its own timeout, or after def when it set
// none (0 waits indefinitely). Its sender gets a timeout receipt with the
// latest partial answer, and the request with the handoffs it made is
// cancelled through the usual reconciliation. It returns how many requests
// timed out.
func (s *Store) ExpireHandoffs(ctx context.Context, def time.Duration) (int, error) {
	now := s.now()
	var defaultCutoff any // NULL disables only the default-timeout range scan
	if def > 0 {
		defaultCutoff = now.Add(-def).UnixNano()
	}
	rows, err := s.db.QueryContext(ctx, dueHandoffChains, now.UnixNano(), defaultCutoff)
	if err != nil {
		return 0, err
	}
	chains, err := readChains(rows)
	if err != nil {
		return 0, err
	}
	expired := 0
	for _, c := range chains {
		count := 0
		err := s.tx(ctx, func(tx *sql.Tx) error {
			p, err := policyTx(ctx, tx, c.root)
			if err != nil || p.Cancelling {
				return err // the whole task is already being cancelled
			}
			turns, requests, err := handoffs(ctx, tx, c.team, c.root)
			if err != nil {
				return err
			}
			now := s.now()
			for _, h := range requests {
				if h.requester == "" {
					continue
				}
				if !h.pending || h.abandoned() {
					// A requester may have left before a receipt could be
					// delivered. Retire its settled deadline on this pass.
					if err := clearHandoffClock(ctx, tx, h.request); err != nil {
						return err
					}
					continue
				}
				limit := def
				if h.timeout > 0 {
					limit = time.Duration(h.timeout) * time.Minute
				}
				if limit <= 0 || now.Before(h.created.Add(limit)) {
					continue
				}
				if err := s.timeOut(ctx, tx, c.team, c.root, h, turns, int(limit/time.Minute), now); err != nil {
					return err
				}
				count++
			}
			return nil
		})
		if err != nil {
			return expired, err
		}
		expired += count
	}
	return expired, nil
}

// timeOut answers an overdue request with a timeout receipt, then cancels
// its unfinished jobs and those of the handoffs it made. The receipt is
// queued first, so its sender stays unsettled until the receipt is handled.
func (s *Store) timeOut(ctx context.Context, tx *sql.Tx, teamID, root string, h *handoff, turns map[string]*handoff, minutes int, now time.Time) error {
	h.timedOut = true
	if _, err := tx.ExecContext(ctx, `UPDATE jobs SET timed_out=1 WHERE id=?`, h.request); err != nil {
		return err
	}
	for id, turn := range turns {
		if turn != nil && id == turn.request && turn.within(h) {
			if err := clearHandoffClock(ctx, tx, id); err != nil {
				return err
			}
		}
	}
	if err := eventTx(ctx, tx, teamID, root, h.request, "handoff", "timed_out", now); err != nil {
		return err
	}
	if active, err := requesterActive(ctx, tx, teamID, root, h, now); err != nil {
		return err
	} else if active {
		request, err := jobTx(ctx, tx, h.request)
		if err != nil {
			return err
		}
		var partial *team.Job
		excerpt := ""
		if h.answer != "" {
			answer, err := jobTx(ctx, tx, h.answer)
			if err != nil {
				return err
			}
			if answer.Result != nil {
				partial, excerpt = &answer, *answer.Result
			}
		}
		payload := team.TimeoutReceipt(request, minutes, partial, excerpt)
		if err := insertReceipt(ctx, tx, teamID, root, h, team.Identity(h.request, "timeout"), payload, now); err != nil {
			return err
		}
	}
	jobs, err := jobsTx(ctx, tx, `team_id=? AND root=? AND status NOT IN ('completed','failed','cancelled') ORDER BY seq`, teamID, root)
	if err != nil {
		return err
	}
	for _, j := range jobs {
		if !turns[j.ID].within(h) || j.Status == team.StatusCancelling {
			continue
		}
		if j.Status == team.StatusQueued || j.SessionID == "" && j.Input == "" {
			if _, err := s.finishTx(ctx, tx, j, team.StatusCancelled, "", "Cancelled: the requester stopped waiting for this handoff"); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE jobs SET status='cancelling',permission='',decision='' WHERE id=?`, j.ID); err != nil {
			return err
		}
		if err := eventTx(ctx, tx, teamID, root, j.ID, team.EventJob, team.StatusCancelling, now); err != nil {
			return err
		}
	}
	return nil
}
