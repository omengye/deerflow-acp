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
	request, requester string
	parent             *handoff
	answer             string
	pending, cancelled bool
}

// settleHandoffs runs in the finishing job's transaction. Requests point to
// the turn that delegated them; receipts point to the request being answered.
// Both links go to earlier rows, so two passes over the chain suffice even
// when the same member appears at several depths or delegates during a receipt.
func settleHandoffs(ctx context.Context, tx *sql.Tx, finished team.Job, now time.Time) error {
	rows, err := tx.QueryContext(ctx, `SELECT id,kind,parent_id,source_member_id,status FROM jobs WHERE team_id=? AND root=? ORDER BY seq`, finished.TeamID, finished.Root)
	if err != nil {
		return err
	}
	turns := map[string]*handoff{}
	var requests []*handoff
	for rows.Next() {
		var id, kind, parent, source, status string
		if err := rows.Scan(&id, &kind, &parent, &source, &status); err != nil {
			rows.Close()
			return err
		}
		var h *handoff
		if kind == team.KindRequest {
			h = &handoff{request: id, requester: source, parent: turns[parent], cancelled: status == team.StatusCancelled}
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
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for i := len(requests) - 1; i >= 0; i-- {
		h := requests[i]
		if h.pending && h.parent != nil {
			h.parent.pending = true
		}
	}
	for h := turns[finished.ID]; h != nil && !h.pending && h.requester != ""; h = h.parent {
		if h.cancelled || h.answer == "" {
			continue
		}
		receipt := team.Identity(h.answer, "receipt")
		if _, sent := turns[receipt]; sent {
			continue
		}
		var active bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM members WHERE team_id=? AND id=? AND removed_at='')`, finished.TeamID, h.requester).Scan(&active); err != nil {
			return err
		}
		if !active {
			if err := addMessageTx(ctx, tx, finished.TeamID, team.Message{JobID: h.request, MemberID: h.requester, Kind: "receipt_skipped", Text: "The requester has left the team; the result was not returned"}, now); err != nil {
				return err
			}
			continue
		}
		// This receipt is now pending work for the parent. Its completion
		// will settle the next level, including any other finished branches.
		return enqueueReceipt(ctx, tx, h, receipt, now)
	}
	return nil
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
	payload := team.Receipt(h.request, answer, excerpt, total)
	var scope, profile string
	if err = tx.QueryRowContext(ctx, `SELECT coalesce(p.scope_id,''),coalesce(p.profile,'') FROM jobs c LEFT JOIN jobs p ON p.id=c.parent_id WHERE c.id=?`, h.request).Scan(&scope, &profile); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO jobs(id,team_id,member_id,source_member_id,kind,root,parent_id,text,status,created_at,scope_id,profile) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
		id, answer.TeamID, h.requester, answer.MemberID, team.KindReceipt, answer.Root, h.request, payload, team.StatusQueued, stamp(now), scope, profile); err != nil {
		return err
	}
	return eventTx(ctx, tx, answer.TeamID, answer.Root, id, team.EventJob, team.StatusQueued, now)
}
