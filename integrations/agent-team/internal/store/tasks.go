package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

// Task summarises the handoff chain started by root.
func (s *Store) Task(ctx context.Context, root string) (team.Task, error) {
	var t team.Task
	err := s.tx(ctx, func(tx *sql.Tx) error { var err error; t, err = taskTx(ctx, tx, root); return err })
	return t, err
}

func taskTx(ctx context.Context, q querier, root string) (team.Task, error) {
	jobs, err := jobsTx(ctx, q, `team_id=(SELECT team_id FROM jobs WHERE id=?) AND root=? ORDER BY seq`, root, root)
	if err != nil {
		return team.Task{}, err
	}
	if len(jobs) > 0 {
		t := summarize(jobs)
		jobIDs := make([]string, len(jobs))
		for i, j := range jobs {
			jobIDs[i] = j.ID
		}
		toolCalls, err := toolCallsForJobsTx(ctx, q, jobIDs)
		if err != nil {
			return t, err
		}
		for i := range t.Steps {
			if calls := toolCalls[t.Steps[i].ID]; len(calls) > 0 {
				t.Steps[i].ToolCalls = calls
			}
		}
		t.Policy, err = policyTx(ctx, q, root)
		if err != nil {
			return t, err
		}
		if t.Policy.Access != "" {
			t.Policy.Acceptance = "unverified"
			if t.Policy.Evidence != "" {
				t.Policy.Acceptance = "accepted"
			}
		}
		if t.Policy.Cancelling && t.Unfinished > 0 {
			t.Answer = nil
			t.Status = team.StatusCancelling
			if len(t.Blocked) > 0 {
				t.Status = team.StatusBlocked
			}
		}
		if t.Policy.Cancelling && t.Unfinished == 0 && t.Outcomes[team.StatusCancelled] > 0 {
			t.Status = team.StatusCancelled
		}
		err = q.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq),0) FROM events WHERE root=?`, root).Scan(&t.Cursor)
		return t, err
	}
	t := team.Task{Root: root, HistoryExpired: true}
	err = q.QueryRowContext(ctx, `SELECT team_id,member_id,task_status,COALESCE((SELECT max(seq) FROM events WHERE root=?),0) FROM tombstones WHERE id=? AND root=id`, root, root).Scan(&t.TeamID, &t.MemberID, &t.Status, &t.Cursor)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return t, err
}

// WaitRoot resolves a live job or an original request retained for deduplication.
func (s *Store) WaitRoot(ctx context.Context, ref string) (string, error) {
	if len(ref) < 6 || len(ref) > 32 {
		return "", ErrNotFound
	}
	// IDs are hex; this inclusive range covers exactly the matching prefix.
	end := ref + "g"
	rows, err := s.db.QueryContext(ctx, `SELECT root FROM jobs WHERE id BETWEEN ? AND ?
		UNION ALL SELECT root FROM tombstones WHERE id BETWEEN ? AND ? LIMIT 2`, ref, end, ref, end)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var root string
	for rows.Next() {
		if root != "" {
			return "", team.Invalid("job prefix %q is ambiguous", ref)
		}
		if err := rows.Scan(&root); err != nil {
			return "", err
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if root == "" {
		return "", ErrNotFound
	}
	return root, nil
}

// The root is the first job in creation order, even when it was retried.
func summarize(jobs []team.Job) team.Task {
	first := jobs[0]
	t := team.Task{Root: first.Root, TeamID: first.TeamID, MemberID: first.MemberID, Jobs: len(jobs), Outcomes: map[string]int{}}
	var answer *team.Job
	// A request belongs to its delegating turn. A receipt belongs to its
	// requester's scope, including the receipt that reports a timeout.
	detached := map[string]bool{}
	pending, waiting, blocked := 0, false, false
	for i, j := range jobs {
		if j.TimedOut || detached[j.ScopeID] || j.Kind == team.KindRequest && detached[j.ParentID] {
			detached[j.ID] = true
		}
		t.Outcomes[j.Status]++
		t.Steps = append(t.Steps, team.TaskStep{ID: j.ID, ParentID: j.ParentID, Kind: j.Kind, MemberID: j.MemberID, Status: j.Status, ToolsUsed: j.ToolsUsed, Profile: j.Profile, Reason: j.Error, TimedOut: j.TimedOut})
		if j.Kind == team.KindReceipt {
			state := "delivered"
			switch j.Status {
			case team.StatusCompleted:
				state = "processed"
			case team.StatusFailed, team.StatusCancelled:
				state = j.Status
			}
			t.Receipts = append(t.Receipts, team.ReceiptView{ID: j.ID, RequestID: j.ParentID, MemberID: j.MemberID, State: state})
		}
		switch {
		case !team.Terminal(j.Status):
			t.Unfinished++
			if !detached[j.ID] {
				pending++
				waiting = waiting || j.Status == team.StatusWaitingInput
				blocked = blocked || j.Status == team.StatusBlocked
			}
			// A submitted decision can be waiting for execution capacity. Never
			// offer that approval a second time while its callback is pending.
			if j.Status == team.StatusWaitingInput && j.Decision == "" {
				t.Waiting = append(t.Waiting, j)
			}
			if j.Status == team.StatusBlocked {
				t.Blocked = append(t.Blocked, j)
			}
		case j.MemberID == t.MemberID && j.ScopeID == first.ScopeID && (answer == nil || !j.CompletedAt.Before(*answer.CompletedAt)):
			answer = &jobs[i]
		}
	}
	switch {
	case waiting:
		t.Status = team.StatusWaitingInput
	case blocked:
		t.Status = team.StatusBlocked
	case pending > 0:
		t.Status = team.StatusRunning
	case answer != nil:
		t.Status = answer.Status
		t.Answer = answer
	default:
		t.Status = team.StatusFailed
	}
	return t
}

// Events returns change-feed entries after a sequence number, oldest first.
// An empty teamID reads every team.
func (s *Store) Events(ctx context.Context, teamID, root string, after int64, limit int) ([]team.Event, error) {
	if after < 0 || limit < 1 || limit > 1000 {
		return nil, team.Invalid("invalid event cursor or page size (1-1000)")
	}
	rows, err := s.db.QueryContext(ctx, `SELECT seq,team_id,root,job_id,kind,status,created_at FROM events
		WHERE seq>? AND (?='' OR team_id=?) AND (?='' OR root=?) ORDER BY seq LIMIT ?`, after, teamID, teamID, root, root, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []team.Event
	for rows.Next() {
		var e team.Event
		var at string
		if err = rows.Scan(&e.Seq, &e.TeamID, &e.Root, &e.JobID, &e.Kind, &e.Status, &at); err != nil {
			return nil, err
		}
		e.At = parseTime(at)
		out = append(out, e)
	}
	return out, rows.Err()
}

// LastEvent returns the newest sequence number, where a new watcher starts.
func (s *Store) LastEvent(ctx context.Context) (int64, error) {
	var seq int64
	err := s.db.QueryRowContext(ctx, `SELECT coalesce(max(seq),0) FROM events`).Scan(&seq)
	return seq, err
}

// Purge removes handoff chains whose jobs all finished before the cutoff,
// with their outputs and events. Each removed request leaves a tombstone so
// a late retry of its key returns the old outcome instead of running again.
func (s *Store) Purge(ctx context.Context, before time.Time) (int, error) {
	var chains int
	err := s.tx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `WITH chains AS (
            SELECT j.team_id,j.root,coalesce(r.thread,j.root) AS thread,j.status,j.completed_at
            FROM jobs j LEFT JOIN run_roots m ON m.root=j.root LEFT JOIN task_runs r ON r.id=m.run_id
        ), expired AS (
            SELECT thread FROM chains GROUP BY thread
            HAVING sum(status NOT IN ('completed','failed','cancelled'))=0 AND max(completed_at)<?
        )
        SELECT DISTINCT team_id,root FROM chains WHERE thread IN (SELECT thread FROM expired)
        AND thread NOT IN (SELECT thread FROM task_runs WHERE status NOT IN ('completed','failed','cancelled','needs_reply'))`, stamp(before))
		if err != nil {
			return err
		}
		type chain struct{ team, root string }
		var done []chain
		for rows.Next() {
			var c chain
			if err = rows.Scan(&c.team, &c.root); err != nil {
				rows.Close()
				return err
			}
			done = append(done, c)
		}
		rows.Close()
		if err = rows.Err(); err != nil {
			return err
		}
		now := stamp(s.now())
		for _, c := range done {
			if err = s.purgeChainTx(ctx, tx, c.team, c.root, now); err != nil {
				return err
			}
		}
		chains = len(done)
		return nil
	})
	return chains, err
}

func (s *Store) purgeChainTx(ctx context.Context, tx *sql.Tx, teamID, root, now string) error {
	jobs, err := jobsTx(ctx, tx, `team_id=? AND root=? ORDER BY seq`, teamID, root)
	if err != nil {
		return err
	}
	snapshot, err := taskTx(ctx, tx, root)
	if err != nil {
		return err
	}
	taskStatus := snapshot.Status
	for _, j := range jobs {
		// Receipts have IDs derived from their request, so they
		// cannot be requested again by key.
		if j.Kind == team.KindRequest {
			intent := fingerprint(j.MemberID, j.Text)
			if j.ID == j.Root && j.ScopeID != "" {
				if err = tx.QueryRowContext(ctx, `SELECT submission FROM task_policies WHERE root=?`, j.Root).Scan(&intent); err != nil {
					return err
				}
			}
			if _, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO tombstones(id,team_id,member_id,root,fingerprint,status,task_status,purged_at) VALUES(?,?,?,?,?,?,?,?)`,
				j.ID, j.TeamID, j.MemberID, j.Root, intent, j.Status, taskStatus, now); err != nil {
				return err
			}
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM job_tool_calls WHERE job_id=?`, j.ID); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM job_outputs WHERE job_id=?`, j.ID); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM events WHERE team_id=? AND root=?`, teamID, root); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM jobs WHERE team_id=? AND root=?`, teamID, root); err != nil {
		return err
	}
	if err = eventTx(ctx, tx, teamID, root, root, "task", "history_expired", s.now()); err != nil {
		return err
	}
	return nil
}

// UpdateTeam renames a team or changes its goal. The goal reaches members
// with their next job; inputs already frozen keep the old one.
func (s *Store) UpdateTeam(ctx context.Context, teamID string, name, goal *string) (team.Team, error) {
	var out team.Team
	err := s.tx(ctx, func(tx *sql.Tx) error {
		t, err := teamTx(ctx, tx, teamID)
		if err != nil {
			return err
		}
		if name != nil {
			if t.Name, err = team.Text("team name", *name, team.NameChars); err != nil {
				return err
			}
		}
		if goal != nil {
			if t.Goal, err = team.OptionalText("team goal", *goal, team.GoalChars); err != nil {
				return err
			}
		}
		if _, err = tx.ExecContext(ctx, `UPDATE teams SET name=?, goal=? WHERE id=?`, t.Name, t.Goal, teamID); err != nil {
			return err
		}
		if err = checkBudgetTx(ctx, tx, teamID); err != nil {
			return err
		}
		out = t
		return eventTx(ctx, tx, teamID, "", "", team.EventTeam, "updated", s.now())
	})
	return out, err
}
