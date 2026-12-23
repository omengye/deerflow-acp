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
	Approval string `json:"approval,omitempty"`
	// Only authenticated preflight may supply scopes.
	ExpectedProfiles     map[string]string   `json:"expectedProfiles,omitempty"`
	VerifiedRevision     int64               `json:"-"`
	ExpectedTeamRevision int64               `json:"expectedTeamRevision,omitempty"`
	CompletionPolicy     string              `json:"completionPolicy,omitempty"`
	Prepared             map[string]Prepared `json:"-"`
	Body                 string              `json:"body"`
	MemberIDs            []string            `json:"memberIds"`
	ReplyTo              string              `json:"replyTo,omitempty"`
}

type participant = team.Member

type planStep struct {
	StepSpec
	Delivery                               string `json:"delivery,omitempty"`
	Purpose, Artifact                      string
	Evidence                               Evidence
	Coordinating                           bool
	Wave                                   int
	Profile, WriteKey, Root, Status, Error string
	Attempt                                int
}

type planRun struct {
	ID, TeamID, Thread, Status              string
	Body, LeadID, CompletionPolicy, ReplyTo string
	Missing                                 []string
	LastMissing                             string
	Input                                   RunInput
	Members                                 []participant
	Count                                   *countRule
	Note                                    string
	Brief                                   team.ReviewBrief
	Steps                                   []planStep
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

// ReplyInput supplies the same bounded request to preflight and admission.
// Admission repeats the read in the write transaction. A reply never grants a
// new tool or bypasses a policy reduction made while the question was open.
func (s *Store) ReplyInput(ctx context.Context, teamID, thread string, req CollaborationRequest) (RunInput, error) {
	var in RunInput
	err := s.tx(ctx, func(tx *sql.Tx) error {
		roster, err := membersTx(ctx, tx, teamID)
		if err != nil {
			return err
		}
		in, _, err = replyInput(ctx, tx, teamID, thread, req, roster, false)
		return err
	})
	return in, err
}

func replyInput(ctx context.Context, tx *sql.Tx, teamID, thread string, req CollaborationRequest, roster []team.Member, admit bool) (RunInput, string, error) {
	in := RunInput{Prepared: req.Prepared, ExpectedTeamRevision: req.ExpectedTeamRevision}
	if thread == "" || len(req.MemberIDs) > 0 || req.ReplyTo == "" {
		return in, "", team.Invalid("回答需要沿用原会话和参与成员")
	}
	prev, err := latestRun(ctx, tx, thread)
	if err != nil {
		return in, "", err
	}
	if prev.ID != req.ReplyTo || prev.Status != "needs_reply" || prev.TeamID != teamID || len(prev.Members) == 0 {
		return in, "", team.Invalid("该问题已处理，请刷新会话")
	}
	if req.CompletionPolicy != "" && req.CompletionPolicy != prev.CompletionPolicy {
		return in, "", team.Invalid("回复不能更改完成条件")
	}
	if req.Approval != "" && req.Approval != prev.Input.Approval {
		return in, "", team.Invalid("a reply cannot change the approval mode")
	}
	in.Approval = prev.Input.Approval
	in.Policy = prev.CompletionPolicy
	for _, old := range prev.Members {
		m, ok := FindMember(roster, old.ID)
		if !ok || m != old {
			return in, "", team.Invalid("成员 %s 的身份或配置已变更，请确认后重新提交", old.Name)
		}
		var raw, prepared, ceiling string
		if err = tx.QueryRowContext(ctx, "SELECT grant_json,prepared,ceiling FROM run_members WHERE run_id=? AND member_id=?", prev.ID, m.ID).Scan(&raw, &prepared, &ceiling); err != nil {
			return in, "", err
		}
		var current team.Grant
		var before Prepared
		if err = json.Unmarshal([]byte(raw), &current); err != nil {
			return in, "", err
		}
		if err = json.Unmarshal([]byte(prepared), &before); err != nil {
			return in, "", err
		}
		if admit && before.Key != "" {
			after := req.Prepared[m.ID]
			if after.Key != before.Key || after.Ceiling != ceiling || after.Work.Effective != before.Work.Effective || after.Coordinate.Effective != before.Coordinate.Effective {
				return in, "", team.Invalid("成员 %s 的节点、角色或权限已变化，请核对后重新提交", m.Name)
			}
		}
		in.MemberIDs = append(in.MemberIDs, m.ID)
		in.Grants = append(in.Grants, current)
	}
	return in, prev.CompletionPolicy, nil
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
	if request.ReplyTo == "" {
		request.Approval, err = team.ThreadApproval(request.Approval)
		if err != nil {
			return "", err
		}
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
		var saved []team.Grant
		if request.ReplyTo != "" {
			previous, policy, e := replyInput(ctx, tx, teamID, thread, request, members, true)
			if e != nil {
				return e
			}
			request.MemberIDs, saved, request.CompletionPolicy = previous.MemberIDs, previous.Grants, policy
			run.ReplyTo = request.ReplyTo
			request.Approval = previous.Approval
		}
		if err = run.initialize(ctx, tx, members, request.MemberIDs, grant); err != nil {
			return err
		}
		t, err := teamTx(ctx, tx, teamID)
		if err != nil {
			return err
		}
		if request.VerifiedRevision > 0 && t.Revision != request.VerifiedRevision {
			return conflict(t.Revision)
		}
		run.CompletionPolicy = request.CompletionPolicy
		if run.CompletionPolicy == "" {
			run.CompletionPolicy = t.CompletionPolicy
		}
		if len(run.Members) == 1 {
			run.CompletionPolicy = "free"
		}
		run.Input = RunInput{Approval: request.Approval, Policy: run.CompletionPolicy, Grants: saved, Prepared: request.Prepared, ExpectedTeamRevision: request.ExpectedTeamRevision}
		for _, m := range run.Members {
			if request.ExpectedProfiles != nil && (request.ExpectedProfiles[m.Profile] == "" || request.ExpectedProfiles[m.Profile] != request.Prepared[m.ID].Key) {
				return team.Invalid("节点或工作目录已变更，请刷新团队后重试")
			}
			if request.ReplyTo == "" && (request.VerifiedRevision > 0 || request.Prepared[m.ID].Work.RoleGrant != nil) {
				g := request.Prepared[m.ID].Work.RoleGrant
				if g == nil || g.MemberID != m.ID {
					return team.Invalid("missing role grant for %s", m.Name)
				}
				run.Input.Grants = append(run.Input.Grants, *g)
			}
			run.Input.MemberIDs = append(run.Input.MemberIDs, m.ID)
		}
		if run.Thread == "" {
			run.Thread = team.Identity(teamID, "user", run.requestKey(0))
		}
		if err = run.validatePolicy(); err != nil {
			return err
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
	kind := "work"
	if !step.Coordinating {
		step.Purpose = r.purpose(step.MemberID)
		if step.Purpose == "review" || step.Purpose == "fact_check" {
			target := r.latestArtifact()
			if target == nil || target.Wave >= step.Wave || target.MemberID == step.MemberID || !target.Evidence.current() {
				return team.Invalid("缺少可供独立核查的最新交付版本")
			}
			step.Artifact = target.Artifact
		}
	}
	if step.Coordinating {
		kind = "coordinate"
	}
	job, created, err := s.enqueueTx(ctx, tx, EnqueueRequest{Input: r.Input, RunID: r.ID, Kind: kind, Purpose: step.Purpose, Artifact: step.Artifact, Attempt: step.Attempt, TeamID: r.TeamID, Member: step.MemberID, Text: step.Text, RequestKey: r.requestKey(index),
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
	// All pending assignments in a decision share an admission boundary. On
	// validation failure retain prior results but roll back jobs, scopes and links.
	if !stopping {
		original := append([]planStep(nil), r.Steps...)
		if _, err := tx.ExecContext(ctx, "SAVEPOINT dispatch_wave"); err != nil {
			return err
		}
		for i, step := range original {
			if step.Root != "" || step.Status == "skipped" || team.Terminal(step.Status) {
				continue
			}
			err := s.startStep(ctx, tx, r, i, grant)
			if err == nil {
				err = linkStep(ctx, tx, r, i)
			}
			if err == nil {
				continue
			}
			if !errors.Is(err, team.ErrInvalid) {
				return err
			}
			if _, e := tx.ExecContext(ctx, "ROLLBACK TO dispatch_wave"); e != nil {
				return e
			}
			r.Steps = original
			r.Steps[i].Status, r.Steps[i].Error = team.StatusFailed, err.Error()
			r.Status = "paused"
			_, e := tx.ExecContext(ctx, "RELEASE dispatch_wave")
			return e
		}
		if _, err := tx.ExecContext(ctx, "RELEASE dispatch_wave"); err != nil {
			return err
		}
	}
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
			return team.Invalid("unadmitted step")
		}
		t, err := taskTx(ctx, tx, step.Root)
		if err != nil {
			return err
		}
		step.Status, step.Error = stageResult(t)
		if step.Status == team.StatusCompleted && !step.Coordinating {
			if err = r.publish(ctx, tx, step, t); err != nil {
				return err
			}
		}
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
				step.Artifact = ""
				step.Evidence = Evidence{}
			} else {
				if step.Coordinating || r.Count != nil || r.purpose(step.MemberID) != "work" {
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
