package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/acp"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

// change loads a job inside a transaction and applies fn. fn returns false to
// leave the row untouched.
func (s *Store) change(ctx context.Context, id string, fn func(*sql.Tx, *team.Job) (bool, error)) (team.Job, error) {
	var out team.Job
	err := s.tx(ctx, func(tx *sql.Tx) error {
		j, err := jobTx(ctx, tx, id)
		if err != nil {
			return err
		}
		before := j.Status
		ok, err := fn(tx, &j)
		if err != nil || !ok {
			out = j
			return err
		}
		var result any
		if j.Result != nil {
			result = *j.Result
		}
		var completed any
		if j.CompletedAt != nil {
			completed = stamp(*j.CompletedAt)
		}
		_, err = tx.ExecContext(ctx, `UPDATE jobs SET status=?,input=?,session_id=?,message_id=?,run_id=?,result=?,result_truncated=?,error=?,permission=?,decision=?,completed_at=?,approval_version=? WHERE id=?`,
			j.Status, j.Input, j.SessionID, j.MessageID, j.RunID, result, j.ResultTruncated, j.Error, j.Permission, j.Decision, completed, j.ApprovalVersion, j.ID)
		out = j
		if err != nil || j.Status == before {
			return err
		}
		return eventTx(ctx, tx, j.TeamID, j.Root, j.ID, team.EventJob, j.Status, s.now())
	})
	return out, err
}

// Freeze persists the exact prompt before it is submitted, so a retry after a
// crash resubmits the same input under the same idempotency key.
func (s *Store) Freeze(ctx context.Context, id, sessionID, input string) (team.Job, error) {
	return s.freeze(ctx, id, sessionID, input, "", acp.Binding{}, team.WorkspaceIdentity{})
}

// FreezeManaged pins the confirmed binding, lease and first prompt in one commit.
func (s *Store) FreezeManaged(ctx context.Context, id, input, key string, b acp.Binding, w team.WorkspaceIdentity) (team.Job, error) {
	if !b.Valid || b.ID == "" || b.SessionID == "" || key == "" || w.Key != b.Effective.WorkspaceKey || w.NodeID != b.Effective.NodeID {
		return team.Job{}, team.Invalid("invalid binding")
	}
	return s.freeze(ctx, id, b.SessionID, input, key, b, w)
}
func (s *Store) freeze(ctx context.Context, id, sessionID, input, key string, b acp.Binding, w team.WorkspaceIdentity) (team.Job, error) {
	return s.change(ctx, id, func(tx *sql.Tx, j *team.Job) (bool, error) {
		if j.Status != team.StatusQueued {
			return false, nil
		}
		if b.Valid {
			sc, err := scopeTx(ctx, tx, j.ScopeID)
			if err != nil {
				return false, err
			}
			if b.Scope != j.ScopeID || sc.Member.ID != j.MemberID || sc.Member.TeamID != j.TeamID || sc.Kind != b.Effective.ExecutionKind || sc.Connection != "" && sc.Connection != key || sc.Binding.ID != "" && sc.Binding != b {
				return false, team.Invalid("binding mismatch")
			}
			sc.Binding = b
			if sc.Grant.Writes() {
				if err = lease(ctx, tx, *j, w, sc); err != nil {
					return false, err
				}
			}
			if _, err = tx.ExecContext(ctx, "UPDATE request_scopes SET binding=?,connection_key=? WHERE scope_id=?", encode(b), key, j.ScopeID); err != nil {
				return false, err
			}
			j.ToolMode, j.ToolKey = b.Effective.ApprovalMode, key
			if _, err = tx.ExecContext(ctx, "UPDATE jobs SET tool_mode=?,tool_key=? WHERE id=?", j.ToolMode, key, id); err != nil {
				return false, err
			}
		}
		j.Status, j.SessionID, j.Input, j.Error = team.StatusSubmitting, sessionID, input, ""
		return true, nil
	})
}

// Admitted records the inserted user message of a submitted job.
func (s *Store) Admitted(ctx context.Context, id, messageID, runID string) (team.Job, error) {
	return s.change(ctx, id, func(_ *sql.Tx, j *team.Job) (bool, error) {
		if team.Terminal(j.Status) {
			return false, nil
		}
		j.MessageID, j.RunID, j.Error = messageID, runID, ""
		if j.Status == team.StatusSubmitting || j.Status == team.StatusBlocked {
			j.Status = team.StatusRunning
		}
		return true, nil
	})
}

// WaitForInput records a pending tool approval the user must decide. Only
// the root member of an edit task can ask, under the policy revision it read.
func (s *Store) WaitForInput(ctx context.Context, id, permission string, revision int64) (team.Job, error) {
	return s.change(ctx, id, func(tx *sql.Tx, j *team.Job) (bool, error) {
		if j.Status != team.StatusRunning && j.Status != team.StatusSubmitting {
			return false, nil
		}
		p, err := policyTx(ctx, tx, j.Root)
		if err != nil {
			return false, err
		}
		if revision != p.Revision || p.Access != "edit" || j.ScopeID != j.Root || p.Cancelling {
			return false, team.Invalid("task permissions changed")
		}
		j.ApprovalVersion++
		j.Status, j.Permission, j.Decision = team.StatusWaitingInput, permission, ""
		return true, nil
	})
}

// Decide stores the user's answer to the approval instance it names: a
// one-use option ID or "reject". The service applies it to the live request.
func (s *Store) Decide(ctx context.Context, id, decision string, version int64) (team.Job, error) {
	if decision == "" || len(decision) > 256 {
		return team.Job{}, team.Invalid("a decision is required")
	}
	return s.change(ctx, id, func(tx *sql.Tx, j *team.Job) (bool, error) {
		if j.Status != team.StatusWaitingInput || j.Permission == "" {
			return false, team.Invalid("job %s is not waiting for an approval", j.ID)
		}
		if j.ApprovalVersion != version {
			return false, team.Invalid("approval has changed")
		}
		if j.Decision != "" {
			return false, team.Invalid("approval already decided")
		}

		if decision != "reject" {
			var req struct {
				Options []struct {
					OptionID string `json:"optionId"`
					Kind     string `json:"kind"`
				} `json:"options"`
			}
			if err := json.Unmarshal([]byte(j.Permission), &req); err != nil {
				return false, err
			}
			offered := false
			for _, o := range req.Options {
				if (o.Kind == "allow_once" || o.Kind == rememberTeam) && o.OptionID == decision {
					offered = true
				}
			}
			if !offered {
				return false, team.Invalid("choose an offered approval")
			}
		}
		j.Decision = decision
		return true, eventTx(ctx, tx, j.TeamID, j.Root, j.ID, "approval", "decided", s.now())
	})
}

// TakeDecision commits the decision for the live callback before it is sent.
// A cancellation or restriction that committed first prevents an allow.
func (s *Store) TakeDecision(ctx context.Context, id string, version int64) (string, error) {
	var decision string
	_, err := s.change(ctx, id, func(_ *sql.Tx, j *team.Job) (bool, error) {
		if j.Status != team.StatusWaitingInput || j.Decision == "" {
			return false, nil
		}
		decision = j.Decision
		if j.ApprovalVersion != version {
			decision = "reject"
		}
		j.Status, j.Permission, j.Decision = team.StatusRunning, "", ""
		return true, nil
	})
	return decision, err
}

// Resumed clears an answered approval.
func (s *Store) Resumed(ctx context.Context, id string) (team.Job, error) {
	return s.change(ctx, id, func(tx *sql.Tx, j *team.Job) (bool, error) {
		if j.Status != team.StatusWaitingInput {
			return false, nil
		}
		if _, err := tx.ExecContext(ctx, "UPDATE team_approvals SET state='interrupted' WHERE job_id=? AND state='waiting'", id); err != nil {
			return false, err
		}
		j.Status, j.Permission, j.Decision = team.StatusRunning, "", ""
		return true, nil
	})
}

// Block parks a job whose run outcome the service cannot determine. It keeps
// the head of its conversation's queue until it is rechecked or cancelled;
// other conversations of the member continue.
func (s *Store) Block(ctx context.Context, id, reason string) (team.Job, error) {
	return s.change(ctx, id, func(_ *sql.Tx, j *team.Job) (bool, error) {
		if team.Terminal(j.Status) {
			return false, nil
		}
		j.Status, j.Error, j.Permission, j.Decision = team.StatusBlocked, reason, "", ""
		return true, nil
	})
}

// RecordOpenFailure persists the retry budget per job, including direct CLI
// assignments, nested requests and receipts that have no run_roots row.
func (s *Store) RecordOpenFailure(ctx context.Context, id string) (int, error) {
	var attempts int
	err := s.db.QueryRowContext(ctx, `UPDATE jobs SET open_failures=open_failures+1
		WHERE id=? RETURNING open_failures`, id).Scan(&attempts)
	return attempts, err
}

func (s *Store) ClearOpenFailures(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE jobs SET open_failures=0 WHERE id=? AND open_failures>0`, id)
	return err
}

// Note records why an unfinished job is waiting without changing its state.
func (s *Store) Note(ctx context.Context, id, note string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE jobs SET error=? WHERE id=? AND status NOT IN ('completed','failed','cancelled','blocked') AND error<>?`, note, id, note)
	return err
}

// Recheck returns blocked jobs to the service for another reconciliation.
func (s *Store) Recheck(ctx context.Context) (int64, error) {
	var n int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		blocked, err := jobsTx(ctx, tx, `status='blocked'`)
		if err != nil {
			return err
		}
		now := s.now()
		for _, j := range blocked {
			status := team.StatusRunning
			if j.MessageID == "" {
				status = team.StatusSubmitting
			}
			// Cancellation is irreversible. A blocked lookup must not turn
			// into a fresh submission on restart.
			if j.SessionID == "" {
				if _, err = tx.ExecContext(ctx, `UPDATE jobs SET status='queued',error='' WHERE id=?`, j.ID); err != nil {
					return err
				}
				if err = eventTx(ctx, tx, j.TeamID, j.Root, j.ID, team.EventJob, team.StatusQueued, now); err != nil {
					return err
				}
				continue
			}
			var cancelling bool
			if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE root=? AND job_id=? AND status='cancelling')`, j.Root, j.ID).Scan(&cancelling); err != nil {
				return err
			}
			if cancelling {
				status = team.StatusCancelling
			}
			if _, err = tx.ExecContext(ctx, `UPDATE jobs SET status=?, error='' WHERE id=?`, status, j.ID); err != nil {
				return err
			}
			if err = eventTx(ctx, tx, j.TeamID, j.Root, j.ID, team.EventJob, status, now); err != nil {
				return err
			}
		}
		n = int64(len(blocked))
		return nil
	})
	return n, err
}

// ToolsUsed records that a job's run started tools.
func (s *Store) ToolsUsed(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE jobs SET tools_used=1 WHERE id=? AND tools_used=0`, id)
	return err
}

// JobToolCallsRecord groups active tool calls for one unfinished job.
type JobToolCallsRecord struct {
	TeamID    string          `json:"teamId"`
	Root      string          `json:"root"`
	JobID     string          `json:"jobId"`
	ToolCalls []team.ToolCall `json:"toolCalls"`
}

// UpsertToolCalls persists a job's observed tool invocations idempotently and
// marks tools_used without emitting scheduler change-feed rows.
func (s *Store) UpsertToolCalls(ctx context.Context, jobID string, calls []team.ToolCall) error {
	if len(calls) == 0 {
		return nil
	}
	if len(calls) > team.MaxJobToolCalls {
		calls = calls[:team.MaxJobToolCalls]
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE jobs SET tools_used=1 WHERE id=? AND tools_used=0`, jobID); err != nil {
			return err
		}
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO job_tool_calls(job_id,seq,call_id,name,status,receipt_state,summary,error,started_at,completed_at)
			VALUES(?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(job_id, call_id) DO UPDATE SET
				name = CASE WHEN excluded.name<>'' THEN excluded.name ELSE job_tool_calls.name END,
				status = CASE WHEN excluded.status<>'' THEN excluded.status ELSE job_tool_calls.status END,
				receipt_state = CASE WHEN excluded.receipt_state<>'' THEN excluded.receipt_state ELSE job_tool_calls.receipt_state END,
				summary = CASE WHEN excluded.summary<>'' THEN excluded.summary ELSE job_tool_calls.summary END,
				error = CASE WHEN excluded.error<>'' THEN excluded.error ELSE job_tool_calls.error END,
				started_at = CASE WHEN job_tool_calls.started_at<>'' THEN job_tool_calls.started_at ELSE excluded.started_at END,
				completed_at = CASE WHEN excluded.completed_at<>'' THEN excluded.completed_at ELSE job_tool_calls.completed_at END`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for i, c := range calls {
			callID := strings.TrimSpace(c.CallID)
			if callID == "" {
				continue
			}
			seq := c.Seq
			if seq <= 0 {
				seq = int64(i + 1)
			}
			var started, completed string
			if c.StartedAt != nil && !c.StartedAt.IsZero() {
				started = stamp(*c.StartedAt)
			}
			if c.CompletedAt != nil && !c.CompletedAt.IsZero() {
				completed = stamp(*c.CompletedAt)
			}
			summary, _ := team.Truncate(c.Summary, 320)
			errText, _ := team.Truncate(c.Error, 600)
			if _, err := stmt.ExecContext(ctx, jobID, seq, callID, c.Name, c.Status, c.ReceiptState, summary, errText, started, completed); err != nil {
				return err
			}
		}
		return nil
	})
}

// JobToolCalls returns all recorded tool calls for one job in sequence order.
func (s *Store) JobToolCalls(ctx context.Context, jobID string) ([]team.ToolCall, error) {
	byJob, err := toolCallsForJobsTx(ctx, s.db, []string{jobID})
	if err != nil {
		return nil, err
	}
	return byJob[jobID], nil
}

// ActiveJobToolCalls returns recorded tool calls for all currently unfinished jobs.
func (s *Store) ActiveJobToolCalls(ctx context.Context) ([]JobToolCallsRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT j.team_id,j.root,j.id,t.seq,t.call_id,t.name,t.status,t.receipt_state,t.summary,t.error,t.started_at,t.completed_at
		FROM job_tool_calls t JOIN jobs j ON j.id=t.job_id
		WHERE j.status NOT IN ('completed','failed','cancelled')
		ORDER BY j.seq, t.seq`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var records []JobToolCallsRecord
	index := map[string]int{}
	for rows.Next() {
		var teamID, root, jobID, started, completed string
		var c team.ToolCall
		if err := rows.Scan(&teamID, &root, &jobID, &c.Seq, &c.CallID, &c.Name, &c.Status, &c.ReceiptState, &c.Summary, &c.Error, &started, &completed); err != nil {
			return nil, err
		}
		if started != "" {
			ts := parseTime(started)
			c.StartedAt = &ts
		}
		if completed != "" {
			ts := parseTime(completed)
			c.CompletedAt = &ts
		}
		pos, ok := index[jobID]
		if !ok {
			pos = len(records)
			index[jobID] = pos
			records = append(records, JobToolCallsRecord{TeamID: teamID, Root: root, JobID: jobID})
		}
		records[pos].ToolCalls = append(records[pos].ToolCalls, c)
	}
	return records, rows.Err()
}

func toolCallsForJobsTx(ctx context.Context, q querier, jobIDs []string) (map[string][]team.ToolCall, error) {
	out := map[string][]team.ToolCall{}
	if len(jobIDs) == 0 {
		return out, nil
	}
	placeholders := make([]string, len(jobIDs))
	args := make([]any, len(jobIDs))
	for i, id := range jobIDs {
		placeholders[i] = "?"
		args[i] = id
	}
	rows, err := q.QueryContext(ctx, `SELECT job_id,seq,call_id,name,status,receipt_state,summary,error,started_at,completed_at
		FROM job_tool_calls WHERE job_id IN (`+strings.Join(placeholders, ",")+`) ORDER BY job_id, seq`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var jobID, started, completed string
		var c team.ToolCall
		if err := rows.Scan(&jobID, &c.Seq, &c.CallID, &c.Name, &c.Status, &c.ReceiptState, &c.Summary, &c.Error, &started, &completed); err != nil {
			return nil, err
		}
		if started != "" {
			ts := parseTime(started)
			c.StartedAt = &ts
		}
		if completed != "" {
			ts := parseTime(completed)
			c.CompletedAt = &ts
		}
		out[jobID] = append(out[jobID], c)
	}
	return out, rows.Err()
}

// Output returns a job's full answer; jobs.result keeps only its excerpt.
func (s *Store) Output(ctx context.Context, id string) (string, error) {
	return outputTx(ctx, s.db, id)
}

// A short answer lives inline. A missing long answer is unavailable, never
// a successful last page consisting solely of the excerpt.
func outputTx(ctx context.Context, q querier, id string) (string, error) {
	var text sql.NullString
	var truncated bool
	err := q.QueryRowContext(ctx, `SELECT j.result_truncated,
		CASE WHEN j.result_truncated THEN o.text ELSE j.result END
		FROM jobs j LEFT JOIN job_outputs o ON o.job_id=j.id WHERE j.id=?`, id).Scan(&truncated, &text)
	if errors.Is(err, sql.ErrNoRows) || err == nil && truncated && !text.Valid {
		return "", ErrNotFound
	}
	return text.String, err
}

// Cancel stops a job. A queued job ends at once; a submitted one becomes
// cancelling until its admission and member execution have been reconciled.
func (s *Store) Cancel(ctx context.Context, id string) (team.Job, error) {
	var out team.Job
	err := s.tx(ctx, func(tx *sql.Tx) error {
		j, err := jobTx(ctx, tx, id)
		if err != nil {
			return err
		}
		switch j.Status {
		case team.StatusQueued:
			out, err = s.finishTx(ctx, tx, j, team.StatusCancelled, "", "Request cancelled before it started")
		case team.StatusBlocked, team.StatusSubmitting, team.StatusRunning, team.StatusWaitingInput:
			if j.SessionID == "" && j.Input == "" {
				out, err = s.finishTx(ctx, tx, j, team.StatusCancelled, "", "Cancelled before submission")
				break
			}
			j.Status = team.StatusCancelling
			j.Permission, j.Decision = "", ""
			if _, err = tx.ExecContext(ctx, `UPDATE jobs SET status=?,permission='',decision='' WHERE id=?`, j.Status, j.ID); err == nil {
				err = eventTx(ctx, tx, j.TeamID, j.Root, j.ID, team.EventJob, j.Status, s.now())
			}
			out = j
		case team.StatusCancelling:
			out = j
		default:
			return team.Invalid("job %s already finished as %s", j.ID, j.Status)
		}
		return err
	})
	return out, err
}

// Finish ends a job. Its result and the receipt that returns it to the
// requesting member commit together, so a crash cannot lose the handoff.
// The full answer is kept; receipts and listings use its excerpt.
func (s *Store) Finish(ctx context.Context, id, status, answer, errText string) (team.Job, error) {
	var out team.Job
	var proof Evidence
	if status == team.StatusCompleted {
		var err error
		proof, err = s.collectEvidence(ctx, id, answer)
		if err != nil {
			return out, err
		}
	}
	err := s.tx(ctx, func(tx *sql.Tx) error {
		j, err := jobTx(ctx, tx, id)
		if err != nil {
			return err
		}
		if !team.Terminal(j.Status) && status == team.StatusCompleted {
			if _, err = tx.ExecContext(ctx, "INSERT INTO job_evidence(job_id,data) VALUES(?,?)", j.ID, encode(proof)); err != nil {
				return err
			}
			if err = sealVerdict(ctx, tx, j); err != nil {
				return err
			}
		}
		out, err = s.finishTx(ctx, tx, j, status, answer, errText)
		return err
	})
	return out, err
}

func (s *Store) finishTx(ctx context.Context, tx *sql.Tx, j team.Job, status, answer, errText string) (team.Job, error) {
	if team.Terminal(j.Status) {
		return j, nil
	}
	now := s.now()
	if cut, over := team.Truncate(answer, team.MaxOutputBytes); over {
		answer = cut + "\n[The member's answer exceeded the stored maximum and was cut here.]"
	}
	result, truncated := team.TruncateResult(answer)
	var stored any
	if status != team.StatusCancelled && (answer != "" || status == team.StatusCompleted) {
		stored = result
		j.Result = &result
		if truncated {
			if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO job_outputs(job_id,team_id,text) VALUES(?,?,?)`, j.ID, j.TeamID, answer); err != nil {
				return j, err
			}
		}
	} else {
		truncated = false
	}
	j.Status, j.Error, j.ResultTruncated, j.CompletedAt, j.Permission, j.Decision = status, errText, truncated, &now, "", ""
	if _, err := tx.ExecContext(ctx, `UPDATE jobs SET status=?,result=?,result_truncated=?,error=?,permission='',decision='',completed_at=? WHERE id=?`,
		status, stored, truncated, errText, stamp(now), j.ID); err != nil {
		return j, err
	}
	if err := eventTx(ctx, tx, j.TeamID, j.Root, j.ID, team.EventJob, status, now); err != nil {
		return j, err
	}
	sc, err := scopeTx(ctx, tx, j.ScopeID)
	if err != nil {
		return j, err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE team_approvals SET state='interrupted' WHERE job_id=? AND state='waiting'", j.ID); err != nil {
		return j, err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM workspace_leases WHERE job_id=? AND attempt=? AND generation=?", j.ID, sc.Attempt, team.Identity(j.ID, sc.Binding.ID)); err != nil {
		return j, err
	}
	p, err := policyTx(ctx, tx, j.Root)
	if err != nil {
		return j, err
	}
	if !p.Cancelling && (j.Kind != team.KindRequest || j.SourceMemberID != "") {
		if err = settleHandoffs(ctx, tx, j, now); err != nil {
			return j, err
		}
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM task_artifact_leases WHERE root=? AND NOT EXISTS(SELECT 1 FROM jobs WHERE root=? AND status NOT IN ('completed','failed','cancelled'))`, j.Root, j.Root); err != nil {
		return j, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE task_policies SET write_key='' WHERE root=? AND NOT EXISTS(SELECT 1 FROM jobs WHERE root=? AND status NOT IN ('completed','failed','cancelled'))`, j.Root, j.Root)
	return j, err
}

// Executing returns the head job of a member's task conversation when it is
// running; tools use it to check that their conversation is still executing.
// Each conversation is its own queue: its request and the receipts that
// return to it run one at a time, while other conversations run in parallel.
func (s *Store) Executing(ctx context.Context, teamID, memberID, scope string) (team.Job, bool, error) {
	head, err := scopeHeadTx(ctx, s.db, teamID, memberID, scope)
	if err != nil || len(head) == 0 {
		return team.Job{}, false, err
	}
	j := head[0]
	return j, j.Status == team.StatusSubmitting || j.Status == team.StatusRunning, nil
}

// ScopeBusy tells whether a task conversation still has unfinished jobs.
func (s *Store) ScopeBusy(ctx context.Context, teamID, memberID, scope string) (bool, error) {
	var busy bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jobs WHERE team_id=? AND member_id=? AND scope_id=? AND status NOT IN ('completed','failed','cancelled'))`, teamID, memberID, scope).Scan(&busy)
	return busy, err
}

func scopeHeadTx(ctx context.Context, q querier, teamID, memberID, scope string) ([]team.Job, error) {
	return jobsTx(ctx, q, `team_id=? AND member_id=? AND scope_id=? AND status NOT IN ('completed','failed','cancelled') ORDER BY seq LIMIT 1`, teamID, memberID, scope)
}
