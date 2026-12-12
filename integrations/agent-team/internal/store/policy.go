package store

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

func policyTx(ctx context.Context, q querier, root string) (p team.TaskPolicy, err error) {
	var brief string
	err = q.QueryRowContext(ctx, `SELECT access,target,revision,cancel_requested,evidence,artifact_sha256,brief FROM task_policies WHERE root=?`, root).
		Scan(&p.Access, &p.Target, &p.Revision, &p.Cancelling, &p.Evidence, &p.ArtifactSHA256, &brief)
	if err == nil && brief != "" {
		err = json.Unmarshal([]byte(brief), &p.Brief)
	}
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return
}

func (s *Store) Policy(ctx context.Context, root string) (team.TaskPolicy, error) {
	return policyTx(ctx, s.db, root)
}

// A write already granted can be finishing when its policy is narrowed.
// Retain any previous target until every turn in the task is reconciled.
func reserveArtifact(ctx context.Context, tx *sql.Tx, root, key string) error {
	if key == "" {
		return nil
	}
	var owner string
	err := tx.QueryRowContext(ctx, `INSERT INTO task_artifact_leases(artifact,root) VALUES(?,?)
		ON CONFLICT(artifact) DO UPDATE SET root=excluded.root WHERE task_artifact_leases.root=excluded.root RETURNING root`, key, root).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return team.Invalid("artifact already has a writer")
	}
	return err
}

// SetPolicy is a user operation. One live task can reserve an artifact.
// Only the original assigned member may edit it. Each call still needs approval.
func (s *Store) SetPolicy(ctx context.Context, root string, rev int64, access, target, key string) error {
	if access != "review" && access != "edit" || access == "edit" && (key == "" || target == "") || access == "review" && (target != "" || key != "") {
		return team.Invalid("choose review or one named edit target")
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		j, err := jobTx(ctx, tx, root)
		if err != nil {
			return err
		}
		p, err := policyTx(ctx, tx, root)
		if err != nil {
			return err
		}
		if j.ID != j.Root || p.Access == "" || p.Revision != rev || p.Cancelling {
			return team.Invalid("stale or unavailable task policy")
		}
		var active bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jobs WHERE root=? AND status NOT IN ('completed','failed','cancelled'))`, root).Scan(&active); err != nil {
			return err
		}
		if !active {
			return team.Invalid("task already finished")
		}
		if err = reserveArtifact(ctx, tx, root, key); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE task_policies SET access=?,target=?,write_key=?,revision=revision+1,evidence='' WHERE root=?`, access, target, key, root); err != nil {
			return err
		}
		// The original callback will consume a rejection before another can open.
		if _, err = tx.ExecContext(ctx, `UPDATE jobs SET decision='reject',approval_version=approval_version+1 WHERE root=? AND status='waiting_input'`, root); err != nil {
			return err
		}
		return eventTx(ctx, tx, j.TeamID, root, root, "policy", "updated", s.now())
	})
}

func (s *Store) CancelTask(ctx context.Context, root string) error {
	return s.tx(ctx, func(tx *sql.Tx) error { return s.cancelTaskTx(ctx, tx, root) })
}

func (s *Store) cancelTaskTx(ctx context.Context, tx *sql.Tx, root string) error {
	jobs, err := jobsTx(ctx, tx, `root=? ORDER BY seq`, root)
	if err != nil {
		return err
	}
	if len(jobs) == 0 {
		return ErrNotFound
	}
	if summarize(jobs).Unfinished == 0 {
		return nil
	}
	p, err := policyTx(ctx, tx, root)
	if err != nil || p.Cancelling {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO task_policies(root,cancel_requested) VALUES(?,1) ON CONFLICT(root) DO UPDATE SET cancel_requested=1,revision=revision+1,evidence=''`, root); err != nil {
		return err
	}
	if err = eventTx(ctx, tx, jobs[0].TeamID, root, root, "task", "cancel_requested", s.now()); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE jobs SET handoff_clock_ns=NULL WHERE team_id=? AND root=? AND handoff_clock_ns IS NOT NULL`, jobs[0].TeamID, root); err != nil {
		return err
	}
	for _, j := range jobs {
		if team.Terminal(j.Status) || j.Status == team.StatusCancelling {
			continue
		}
		if j.Status == team.StatusQueued || (j.SessionID == "" && j.Input == "") {
			if _, err = s.finishTx(ctx, tx, j, team.StatusCancelled, "", "Task cancelled before submission"); err != nil {
				return err
			}
			continue
		}
		if _, err = tx.ExecContext(ctx, `UPDATE jobs SET status='cancelling',permission='',decision='' WHERE id=?`, j.ID); err != nil {
			return err
		}
		if err = eventTx(ctx, tx, j.TeamID, root, j.ID, team.EventJob, team.StatusCancelling, s.now()); err != nil {
			return err
		}
	}
	return nil
}

// Accept records the user's explicit verification separately from a member's answer.
func (s *Store) Accept(ctx context.Context, root string, rev int64, evidence, digest string) error {
	evidence, err := team.Text("verification evidence", evidence, team.ContentChars)
	if err != nil {
		return err
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		t, err := taskTx(ctx, tx, root)
		if err != nil {
			return err
		}
		if t.Status != team.StatusCompleted || t.Policy.Access == "" || t.Policy.Cancelling {
			return team.Invalid("acceptance requires a completed task and its current revision")
		}
		if t.Unfinished > 0 {
			return team.Invalid("wait for cancellation reconciliation before accepting this answer")
		}
		if t.Policy.Access == "edit" {
			b, err := hex.DecodeString(digest)
			if err != nil || len(b) != 32 {
				return team.Invalid("verify the SHA-256 of the edited artifact")
			}
		}
		if t.Policy.Evidence == evidence && t.Policy.ArtifactSHA256 == digest && (t.Policy.Revision == rev || t.Policy.Revision == rev+1) {
			return nil
		}
		if t.Policy.Revision != rev {
			return team.Invalid("stale acceptance revision")
		}
		if _, err = tx.ExecContext(ctx, `UPDATE task_policies SET evidence=?,artifact_sha256=?,revision=revision+1 WHERE root=?`, evidence, digest, root); err != nil {
			return err
		}
		return eventTx(ctx, tx, t.TeamID, root, root, "acceptance", "accepted", s.now())
	})
}

// Writable checks the original member's local artifact or gateway session.
func (s *Store) Writable(ctx context.Context, j team.Job, target, key string) (bool, error) {
	return writableTx(ctx, s.db, j, target, key)
}

func writableTx(ctx context.Context, q querier, j team.Job, target, key string) (bool, error) {
	if key == "" || !team.ValidArtifactPath(target) {
		return false, nil
	}
	var ok bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM task_policies p JOIN jobs r ON r.id=p.root JOIN jobs j ON j.root=r.id
		WHERE j.id=? AND j.scope_id=r.id AND j.member_id=r.member_id AND j.status IN ('running','submitting','waiting_input')
		AND p.cancel_requested=0 AND p.write_key=? AND (
			(p.access='edit' AND p.target=?) OR
			(p.access='gateway' AND j.session_id=r.session_id AND j.session_id=? AND j.session_id<>'')
		))`, j.ID, key, target, j.SessionID).Scan(&ok)
	return ok, err
}

// AutoApproveTool commits the one-use grant and its audit event together. Only
// the running job or a receipt in that same member conversation can use it.
func (s *Store) AutoApproveTool(ctx context.Context, j team.Job, key, tool string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		policy, err := policyTx(ctx, tx, j.Root)
		if err != nil {
			return err
		}
		if !policy.AllowsProfileTools() || key == "" || j.SessionID == "" {
			return team.Invalid("member tool approval unavailable")
		}
		var active bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jobs j JOIN jobs owner ON owner.id=j.scope_id
			WHERE j.id=? AND j.team_id=? AND j.root=? AND j.member_id=? AND j.session_id=?
			AND j.status IN ('running','submitting') AND owner.root=j.root AND owner.member_id=j.member_id
			AND owner.session_id=j.session_id AND owner.tool_key=?)`,
			j.ID, j.TeamID, j.Root, j.MemberID, j.SessionID, key).Scan(&active)
		if err != nil {
			return err
		}
		if !active {
			return team.Invalid("member conversation has changed")
		}
		return eventTx(ctx, tx, j.TeamID, j.Root, j.ID, "allow_always", tool, s.now())
	})
}

// AutoApprove rechecks a file-only grant under the same lock as the audit event.
func (s *Store) AutoApprove(ctx context.Context, j team.Job, target, key, tool string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		ok, err := writableTx(ctx, tx, j, target, key)
		if err != nil {
			return err
		}
		if !ok || (tool != "write_file" && tool != "edit_file") {
			return team.Invalid("write grant is unavailable")
		}
		return eventTx(ctx, tx, j.TeamID, j.Root, j.ID, "allow_always", tool, s.now())
	})
}

func (s *Store) ScopedResult(ctx context.Context, scope, id string) (bool, error) {
	var ok bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jobs j WHERE j.id=? AND (
		j.scope_id=? OR j.parent_id IN (SELECT id FROM jobs WHERE scope_id=?) OR j.id IN
		(SELECT json_extract(text,'$.result_job_id') FROM jobs WHERE scope_id=? AND kind='receipt' AND json_valid(text))))`, id, scope, scope, scope).Scan(&ok)
	return ok, err
}
