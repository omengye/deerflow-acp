package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

// A user turn owns one isolated root per attempt. All roots, including
// superseded attempts, remain linked to one sidebar thread until deletion.
type StepSpec struct {
	MemberID string `json:"memberId"`
	Text     string `json:"text"`
	Target   string `json:"target"`
}

// The desktop supplies intent and roster references. Assignments and
// continuation decisions are owned exclusively by the coordinator.
type CollaborationRequest struct {
	Body      string   `json:"body"`
	MemberIDs []string `json:"memberIds"`
	ReplyTo   string   `json:"replyTo,omitempty"`
}

type participant struct {
	ID, Name, Profile string
}

type planStep struct {
	StepSpec
	Coordinating                           bool
	Wave                                   int
	Profile, WriteKey, Root, Status, Error string
	Attempt                                int
}

type planRun struct {
	ID, TeamID, Thread, Status string
	Body, Mode                 string // Mode is read from pre-upgrade runs only.
	Members                    []participant
	Count                      *countRule
	Note                       string
	Brief                      team.ReviewBrief
	Steps                      []planStep
}

type GrantKey func(profile, target string) (string, error)

func (r *planRun) requestKey(index int) string {
	return team.Identity("desktop-step", r.ID, strconv.Itoa(index), strconv.Itoa(r.Steps[index].Attempt))
}

func readRun(row scanner) (planRun, error) {
	var r planRun
	var data string
	if err := row.Scan(&data); err != nil {
		return r, err
	}
	err := json.Unmarshal([]byte(data), &r)
	return r, err
}

func latestRun(ctx context.Context, q querier, thread string) (planRun, error) {
	return readRun(q.QueryRowContext(ctx, `SELECT data FROM task_runs WHERE thread=? ORDER BY seq DESC LIMIT 1`, thread))
}

// Only the conversation's original user root may be used as a thread handle.
func threadJob(ctx context.Context, q querier, id, teamID string) (team.Job, error) {
	j, err := jobTx(ctx, q, id)
	if err != nil {
		return j, err
	}
	if j.Root != id || (teamID != "" && j.TeamID != teamID) {
		return j, ErrNotFound
	}
	var child bool
	err = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM run_roots m JOIN task_runs r ON r.id=m.run_id WHERE m.root=? AND r.thread<>?)`, id, id).Scan(&child)
	if child {
		return j, ErrNotFound
	}
	return j, err
}

func (s *Store) Collaborate(ctx context.Context, teamID, thread, key string, request CollaborationRequest, grant GrantKey) (string, error) {
	key, err := team.Text("request id", key, team.KeyChars)
	if err != nil {
		return "", err
	}
	body, err := team.Text("task", request.Body, team.TaskChars*team.MaxChainRequests)
	if err != nil {
		return "", err
	}
	encoded, err := json.Marshal(request)
	if err != nil {
		return "", err
	}
	intent := team.Identity(thread, string(encoded))
	run := planRun{ID: team.Identity(teamID, "desktop-plan", key), TeamID: teamID, Thread: thread, Status: team.StatusRunning,
		Body: body}
	err = s.tx(ctx, func(tx *sql.Tx) error {
		var existing string
		err := tx.QueryRowContext(ctx, `SELECT thread,fingerprint FROM task_runs WHERE id=?`, run.ID).Scan(&run.Thread, &existing)
		if err == nil {
			if existing != intent {
				return team.Invalid("request id already used for a different plan")
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// Check after idempotent replay and in the same transaction as insertion.
		// A second window may have answered while the card was still visible.
		if request.ReplyTo != "" {
			if thread == "" || len(request.MemberIDs) != 0 {
				return team.Invalid("回答需要沿用原会话和参与成员")
			}
			last, err := latestRun(ctx, tx, thread)
			if err != nil {
				return err
			}
			if last.ID != request.ReplyTo || last.Status != "needs_reply" || last.TeamID != teamID {
				return team.Invalid("该问题已处理，请刷新会话")
			}
		}
		if thread != "" {
			if _, err = threadJob(ctx, tx, thread, teamID); err != nil {
				return err
			}
			busy, err := threadBusy(ctx, tx, thread)
			if err != nil {
				return err
			}
			if busy {
				return team.Invalid("请先完成或取消当前任务")
			}
		}
		members, err := membersTx(ctx, tx, teamID)
		if err != nil {
			return err
		}
		if err = run.initialize(ctx, tx, members, request.MemberIDs, grant); err != nil {
			return err
		}
		if run.Thread == "" {
			run.Thread = team.Identity(teamID, "user", run.requestKey(0))
		}
		// The first root must exist before the thread foreign key is created.
		if err = s.startStep(ctx, tx, &run, 0, grant); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO task_runs(id,thread,team_id,fingerprint,status,data,member_id,updated_at) VALUES(?,?,?,?,?,'',?,?)`,
			run.ID, run.Thread, teamID, intent, run.Status, run.Steps[0].MemberID, stamp(s.now())); err != nil {
			return err
		}
		if run.Thread == run.Steps[0].Root {
			title := strings.Join(strings.Fields(run.Body), " ")
			if chars := []rune(title); len(chars) > team.NameChars {
				title = string(chars[:team.NameChars])
			}
			if _, err = tx.ExecContext(ctx, `INSERT INTO thread_titles(root,title) VALUES(?,?)`, run.Thread, title); err != nil {
				return err
			}
		}
		if err = linkStep(ctx, tx, &run, 0); err != nil {
			return err
		}
		return s.saveRun(ctx, tx, &run)
	})
	return run.Thread, err
}

func linkStep(ctx context.Context, tx *sql.Tx, r *planRun, index int) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO run_roots(root,run_id) VALUES(?,?)`, r.Steps[index].Root, r.ID)
	return err
}

func (s *Store) startStep(ctx context.Context, tx *sql.Tx, r *planRun, index int, grant GrantKey) error {
	step := &r.Steps[index]
	members, err := membersTx(ctx, tx, r.TeamID)
	if err != nil {
		return err
	}
	m, ok := FindMember(members, step.MemberID)
	if !ok || m.Removed || m.ID != step.MemberID || m.Profile != step.Profile {
		return team.Invalid("成员或节点已变更，请检查任务")
	}
	key, err := grant(m.Profile, step.Target)
	if err != nil || key != step.WriteKey {
		return team.Invalid("节点或授权路径已变更，请检查任务")
	}
	access := "review"
	if step.Target != "" {
		access = "edit"
	}
	job, created, err := s.enqueueTx(ctx, tx, EnqueueRequest{TeamID: r.TeamID, Member: step.MemberID, Text: step.Text, RequestKey: r.requestKey(index),
		Access: access, Target: step.Target, WriteKey: key, Brief: r.Brief})
	if err != nil {
		return err
	}
	if !created {
		return team.Invalid("该步骤已派发或已删除")
	}
	step.Root, step.Status, step.Error = job.Root, job.Status, ""
	return nil
}

func (s *Store) saveRun(ctx context.Context, tx *sql.Tx, r *planRun) error {
	member := r.Steps[0].MemberID
	for _, step := range r.Steps {
		if !step.Coordinating && step.Root != "" && step.Status != "skipped" {
			member = step.MemberID
		}
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	now := s.now()
	_, err = tx.ExecContext(ctx, `UPDATE task_runs SET status=?,data=?,member_id=?,updated_at=? WHERE id=?`, r.Status, string(data), member, stamp(now), r.ID)
	if err != nil {
		return err
	}
	return eventTx(ctx, tx, r.TeamID, r.Thread, r.ID, "plan", r.Status, now)
}

// A root's own answer can finish before its delegates or a timed-out
// branch. Do not hand off partial output or a failed delegate's receipt.
func stageResult(t team.Task) (string, string) {
	if t.Unfinished > 0 {
		status := t.Status
		if team.Terminal(status) {
			status = team.StatusRunning
		}
		for _, job := range t.Steps {
			if !team.Terminal(job.Status) && job.Reason != "" {
				return status, job.Reason
			}
		}
		return status, ""
	}
	if t.Status == team.StatusCancelled {
		return team.StatusCancelled, "步骤已取消"
	}
	for _, job := range t.Steps {
		if job.TimedOut {
			return team.StatusFailed, "子任务超时，请重试或跳过"
		}
		if job.Status == team.StatusFailed || job.Status == team.StatusCancelled {
			if job.Reason != "" {
				return team.StatusFailed, job.Reason
			}
			return team.StatusFailed, "成员或子任务未成功完成"
		}
	}
	if t.Status != team.StatusCompleted || t.Answer == nil || t.Answer.Result == nil || strings.TrimSpace(*t.Answer.Result) == "" {
		return team.StatusFailed, "成员没有返回可交接的结果"
	}
	return team.StatusCompleted, ""
}

func (s *Store) AdvancePlans(ctx context.Context, grant GrantKey) error {
	ids, err := stringRows(ctx, s.db, `SELECT id FROM task_runs WHERE status NOT IN ('completed','failed','cancelled','needs_reply') ORDER BY seq`)
	if err != nil {
		return err
	}
	var failures []error
	for _, id := range ids {
		err = s.tx(ctx, func(tx *sql.Tx) error {
			run, err := readRun(tx.QueryRowContext(ctx, `SELECT data FROM task_runs WHERE id=?`, id))
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			if team.Terminal(run.Status) || run.Status == "needs_reply" {
				return nil
			}
			before, _ := json.Marshal(run)
			if err = s.advanceTx(ctx, tx, &run, grant); err != nil {
				return err
			}
			after, _ := json.Marshal(run)
			if string(before) == string(after) {
				return nil
			}
			return s.saveRun(ctx, tx, &run)
		})
		if err != nil {
			failures = append(failures, fmt.Errorf("plan %s: %w", id, err))
		}
	}
	return errors.Join(failures...)
}

func (s *Store) advanceTx(ctx context.Context, tx *sql.Tx, r *planRun, grant GrantKey) error {
	stopping := r.Status == team.StatusCancelling
	failed, active, waiting, blocked := false, false, false, false
	for i := range r.Steps {
		step := &r.Steps[i]
		if step.Status == "skipped" || step.Status == team.StatusCompleted || step.Status == team.StatusCancelled {
			continue
		}
		if step.Status == team.StatusFailed {
			failed = true
			continue
		}
		if step.Root == "" {
			if stopping {
				step.Status = team.StatusCancelled
				continue
			}
			if len(r.Members) == 0 && r.Mode != "parallel" && (active || failed) {
				continue
			}
			// A delayed grant can conflict with another writer. Roll back
			// any partial enqueue without losing the previous step's result.
			if _, err := tx.ExecContext(ctx, "SAVEPOINT dispatch_step"); err != nil {
				return err
			}
			err := s.startStep(ctx, tx, r, i, grant)
			if err != nil {
				if !errors.Is(err, team.ErrInvalid) {
					return err
				}
				if _, rollbackErr := tx.ExecContext(ctx, "ROLLBACK TO dispatch_step"); rollbackErr != nil {
					return rollbackErr
				}
				step.Status, step.Error = team.StatusFailed, err.Error()
				failed = true
			} else {
				if err = linkStep(ctx, tx, r, i); err != nil {
					return err
				}
				active = true
			}
			if _, err = tx.ExecContext(ctx, "RELEASE dispatch_step"); err != nil {
				return err
			}
			continue
		}
		t, err := taskTx(ctx, tx, step.Root)
		if err != nil {
			return err
		}
		step.Status, step.Error = stageResult(t)
		if !stopping && step.Status == team.StatusCancelled {
			step.Status = team.StatusFailed
		}
		if step.Status == team.StatusFailed {
			failed = true
		}
		if t.Unfinished > 0 {
			active = true
		}
		waiting = waiting || len(t.Waiting) > 0
		blocked = blocked || len(t.Blocked) > 0
	}
	switch {
	case stopping && active:
		r.Status = team.StatusCancelling
	case stopping:
		r.Status = team.StatusCancelled
	case waiting:
		r.Status = team.StatusWaitingInput
	case failed:
		r.Status = "paused"
	case blocked:
		r.Status = team.StatusBlocked
	case active:
		r.Status = team.StatusRunning
	case len(r.Members) > 0:
		if err := r.next(ctx, tx); err != nil {
			return err
		}
		if r.Status == team.StatusRunning {
			// next only returns running after appending a new batch. Admit it
			// in this transaction so a restart cannot lose or repeat a decision.
			return s.advanceTx(ctx, tx, r, grant)
		}
	default:
		r.Status = team.StatusCompleted
	}
	return nil
}

func stringRows(ctx context.Context, q querier, query string, args ...any) ([]string, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var values []string
	for rows.Next() {
		var value string
		if err = rows.Scan(&value); err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

const relatedRoots = `SELECT m.root FROM run_roots m JOIN task_runs r ON r.id=m.run_id WHERE r.thread=? UNION SELECT ?`

func threadBusy(ctx context.Context, q querier, root string) (bool, error) {
	var busy bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(
        SELECT 1 FROM task_runs WHERE thread=? AND status NOT IN ('completed','failed','cancelled','needs_reply')
        UNION ALL SELECT 1 FROM jobs WHERE root IN (`+relatedRoots+`) AND status NOT IN ('completed','failed','cancelled'))`,
		root, root, root).Scan(&busy)
	return busy, err
}

type ThreadChange struct {
	Op, TeamID, Thread, RunID, Title, Expected string
	Index, Attempt                             int
}

func (s *Store) ChangeThread(ctx context.Context, c ThreadChange, grant GrantKey) error {
	if c.TeamID == "" {
		return team.Invalid("team required")
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := threadJob(ctx, tx, c.Thread, c.TeamID); err != nil {
			return err
		}
		if c.Expected != "" && (c.Op == "rename" || c.Op == "delete") {
			var current, runID string
			err := tx.QueryRowContext(ctx, `SELECT coalesce(t.title,substr(j.text,1,80)),
                coalesce((SELECT id FROM task_runs WHERE thread=j.id ORDER BY seq DESC LIMIT 1),'')
                FROM jobs j LEFT JOIN thread_titles t ON t.root=j.id WHERE j.id=?`, c.Thread).Scan(&current, &runID)
			if err != nil {
				return err
			}
			if team.Identity(c.Thread, current, runID) != c.Expected {
				return team.Invalid("会话已更新，请刷新后重试")
			}
		}
		switch c.Op {
		case "rename":
			title := strings.TrimSpace(c.Title)
			if title == "" || !utf8.ValidString(title) || utf8.RuneCountInString(title) > team.NameChars || strings.ContainsAny(title, "\r\n") {
				return team.Invalid("请输入 1 至 80 个字符的任务名称")
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO thread_titles(root,title) VALUES(?,?) ON CONFLICT(root) DO UPDATE SET title=excluded.title`, c.Thread, title)
			return err
		case "delete":
			busy, err := threadBusy(ctx, tx, c.Thread)
			if err != nil {
				return err
			}
			if busy {
				return team.Invalid("请先取消任务并等待所有步骤结束")
			}
			roots, err := stringRows(ctx, tx, relatedRoots, c.Thread, c.Thread)
			if err != nil {
				return err
			}
			for _, root := range roots {
				if err = s.purgeChainTx(ctx, tx, c.TeamID, root, stamp(s.now())); err != nil {
					return err
				}
			}
			return nil
		}
		r, err := latestRun(ctx, tx, c.Thread)
		if err != nil {
			return err
		}
		if r.ID != c.RunID || team.Terminal(r.Status) || r.Status == "needs_reply" {
			return team.Invalid("任务已更新，请刷新")
		}
		switch c.Op {
		case "stop":
			r.Status = team.StatusCancelling
			for _, step := range r.Steps {
				if step.Root != "" {
					if err = s.cancelTaskTx(ctx, tx, step.Root); err != nil {
						return err
					}
				}
			}
		case "retry", "skip":
			if r.Status != "paused" || c.Index < 0 || c.Index >= len(r.Steps) {
				return team.Invalid("任务不在暂停状态")
			}
			step := &r.Steps[c.Index]
			if step.Status != team.StatusFailed || step.Attempt != c.Attempt {
				return team.Invalid("步骤已更新，请刷新")
			}
			if c.Op == "retry" {
				step.Root, step.Error, step.Status = "", "", "pending"
				step.Attempt++
			} else {
				if step.Coordinating || r.Count != nil {
					return team.Invalid("该轮必须取得有效回复才可以继续")
				}
				step.Status = "skipped"
				step.Error = ""
			}
		default:
			return team.Invalid("unknown task operation")
		}
		if err = s.advanceTx(ctx, tx, &r, grant); err != nil {
			return err
		}
		return s.saveRun(ctx, tx, &r)
	})
}
