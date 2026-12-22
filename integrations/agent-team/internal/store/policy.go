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
		if access == "edit" && (p.Access != "edit" || p.Target != target) {
			return team.Invalid("task policy may only be narrowed")
		}
		if access == "review" {
			sc, err := scopeTx(ctx, tx, j.ScopeID)
			if err != nil {
				return err
			}
			g := team.Grant{MemberID: j.MemberID, ReadWorkspace: sc.Grant.ReadWorkspace}
			if _, err = restrictTx(ctx, tx, sc.RunID, sc.Revision, g); err != nil {
				return err
			}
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

func (s *Store) ScopedResult(ctx context.Context, scope, id string) (bool, error) {
	sc, err := scopeTx(ctx, s.db, scope)
	if err != nil {
		return false, err
	}
	if sc.Kind != "work" {
		return false, nil
	}
	r, err := runForRoot(ctx, s.db, scope)
	if err == nil {
		var active *planStep
		for i := range r.Steps {
			if r.Steps[i].Root == scope {
				active = &r.Steps[i]
				break
			}
		}
		if active == nil || active.MemberID != sc.Member.ID || active.Attempt != sc.Attempt || active.Coordinating || sc.RunID != r.ID {
			return false, nil
		}
		for _, step := range r.Steps {
			if step.Coordinating || step.Wave >= active.Wave || step.Status != team.StatusCompleted || step.Evidence.ResultID != id {
				continue
			}
			task, e := taskTx(ctx, s.db, step.Root)
			if e != nil {
				return false, e
			}
			return task.Status == team.StatusCompleted && task.Unfinished == 0 && task.Answer != nil && task.Answer.ID == id, nil
		}
		return false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	var ok bool
	err = s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jobs j WHERE j.id=? AND (
		j.scope_id=? OR j.parent_id IN (SELECT id FROM jobs WHERE scope_id=?) OR j.id IN
		(SELECT json_extract(text,'$.result_job_id') FROM jobs WHERE scope_id=? AND kind='receipt' AND json_valid(text))))`, id, scope, scope, scope).Scan(&ok)
	return ok, err
}
