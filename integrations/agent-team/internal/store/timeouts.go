package store

import (
	"context"
	"database/sql"
	"time"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

// ExpireHandoffs ends the wait for peer requests whose answer is overdue: a
// request still unsettled after its own timeout, or after def when it set
// none (0 waits indefinitely). Its sender gets a timeout receipt with the
// latest partial answer, and the request with the handoffs it made is
// cancelled through the usual reconciliation. It returns how many requests
// timed out.
func (s *Store) ExpireHandoffs(ctx context.Context, def time.Duration) (int, error) {
	type chain struct{ team, root string }
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT team_id,root FROM jobs WHERE status NOT IN ('completed','failed','cancelled')`)
	if err != nil {
		return 0, err
	}
	var chains []chain
	for rows.Next() {
		var c chain
		if err := rows.Scan(&c.team, &c.root); err != nil {
			rows.Close()
			return 0, err
		}
		chains = append(chains, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	expired := 0
	for _, c := range chains {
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
				if h.requester == "" || !h.pending || h.abandoned() {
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
				expired++
			}
			return nil
		})
		if err != nil {
			return expired, err
		}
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
