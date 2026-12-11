package store

import (
	"context"
	"database/sql"
	"time"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

// A request and its incoming receipt turns all contribute to one answer.
// Its parent's turn may itself have been processing another receipt.
type handoff struct {
	request, requester, member string
	turn                       string // the job that delegated the request
	parent                     *handoff
	answer                     string
	pending, cancelled         bool
	timedOut                   bool // its sender got a timeout receipt instead
	created                    time.Time
	timeout                    int // minutes; 0 uses the default
}

// abandoned tells whether the request or one it belongs to timed out: no
// receipt of it is wanted any more.
func (h *handoff) abandoned() bool {
	for ; h != nil; h = h.parent {
		if h.timedOut {
			return true
		}
	}
	return false
}

// within tells whether h is r or one of r's handoffs.
func (h *handoff) within(r *handoff) bool {
	for ; h != nil; h = h.parent {
		if h == r {
			return true
		}
	}
	return false
}

// handoffs reads the handoff tree of a task. Requests point to the turn that
// delegated them; receipts point to the request being answered. Both links go
// to earlier rows, so two passes over the chain suffice even when the same
// member appears at several depths or delegates during a receipt. turns maps
// each job to the request it works on.
func handoffs(ctx context.Context, tx *sql.Tx, teamID, root string) (map[string]*handoff, []*handoff, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id,kind,parent_id,source_member_id,member_id,status,timed_out,timeout_minutes,created_at FROM jobs WHERE team_id=? AND root=? ORDER BY seq`, teamID, root)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	turns := map[string]*handoff{}
	var requests []*handoff
	for rows.Next() {
		var id, kind, parent, source, member, status, created string
		var timedOut, timeout int
		if err := rows.Scan(&id, &kind, &parent, &source, &member, &status, &timedOut, &timeout, &created); err != nil {
			return nil, nil, err
		}
		var h *handoff
		if kind == team.KindRequest {
			h = &handoff{request: id, requester: source, member: member, turn: parent, parent: turns[parent], cancelled: status == team.StatusCancelled,
				timedOut: timedOut != 0, created: parseTime(created), timeout: timeout}
			requests = append(requests, h)
		} else if child := turns[parent]; child != nil {
			h = child.parent
		}
		turns[id] = h
		if h != nil {
			if !team.Terminal(status) {
				h.pending = true
			} else if status != team.StatusCancelled {
				h.answer = id // these turns execute serially on the same member
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	// A timed-out request no longer holds up its sender.
	for i := len(requests) - 1; i >= 0; i-- {
		h := requests[i]
		if h.pending && h.parent != nil && !h.timedOut {
			h.parent.pending = true
		}
	}
	return turns, requests, nil
}

// settleHandoffs runs in the finishing job's transaction and returns each
// settled request's answer to its requester as a receipt.
func settleHandoffs(ctx context.Context, tx *sql.Tx, finished team.Job, now time.Time) error {
	turns, _, err := handoffs(ctx, tx, finished.TeamID, finished.Root)
	if err != nil {
		return err
	}
	for h := turns[finished.ID]; h != nil && !h.pending && h.requester != ""; h = h.parent {
		if err := clearHandoffClock(ctx, tx, h.request); err != nil {
			return err
		}
		if h.cancelled || h.answer == "" || h.abandoned() {
			continue
		}
		receipt := team.Identity(h.answer, "receipt")
		if _, sent := turns[receipt]; sent {
			continue
		}
		if active, err := requesterActive(ctx, tx, finished.TeamID, finished.Root, h, now); err != nil {
			return err
		} else if !active {
			continue
		}
		// This receipt is now pending work for the parent. Its completion
		// will settle the next level, including any other finished branches.
		return enqueueReceipt(ctx, tx, h, receipt, now)
	}
	return nil
}

// requesterActive tells whether a request's requester is still in the team.
// A requester that left keeps its result in the record, noted once.
func requesterActive(ctx context.Context, tx *sql.Tx, teamID, root string, h *handoff, now time.Time) (bool, error) {
	var active bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM members WHERE team_id=? AND id=? AND removed_at='')`, teamID, h.requester).Scan(&active); err != nil || active {
		return active, err
	}
	var noted bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE root=? AND job_id=? AND kind='receipt')`, root, h.request).Scan(&noted); err != nil || noted {
		return false, err
	}
	return false, eventTx(ctx, tx, teamID, root, h.request, "receipt", "skipped", now)
}

func enqueueReceipt(ctx context.Context, tx *sql.Tx, h *handoff, id string, now time.Time) error {
	answer, err := jobTx(ctx, tx, h.answer)
	if err != nil {
		return err
	}
	excerpt := answer.Error
	if answer.Result != nil {
		excerpt = *answer.Result
	}
	if excerpt == "" {
		excerpt = answer.Status
	}
	var total int
	if answer.ResultTruncated {
		if err := tx.QueryRowContext(ctx, `SELECT coalesce((SELECT length(CAST(text AS BLOB)) FROM job_outputs WHERE job_id=?),0)`, answer.ID).Scan(&total); err != nil {
			return err
		}
	}
	return insertReceipt(ctx, tx, answer.TeamID, answer.Root, h, id, team.Receipt(h.request, answer, excerpt, total), now)
}

// insertReceipt queues a receipt in the conversation of the turn that
// delegated the request.
func insertReceipt(ctx context.Context, tx *sql.Tx, teamID, root string, h *handoff, id, payload string, now time.Time) error {
	var scope, profile string
	if err := tx.QueryRowContext(ctx, `SELECT scope_id,profile FROM jobs WHERE id=?`, h.turn).Scan(&scope, &profile); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO jobs(id,team_id,member_id,source_member_id,kind,root,parent_id,text,status,created_at,scope_id,profile) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
		id, teamID, h.requester, h.member, team.KindReceipt, root, h.request, payload, team.StatusQueued, stamp(now), scope, profile); err != nil {
		return err
	}
	return eventTx(ctx, tx, teamID, root, id, team.EventJob, team.StatusQueued, now)
}
