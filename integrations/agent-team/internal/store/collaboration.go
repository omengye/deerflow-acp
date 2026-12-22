package store

import (
	"context"
	"database/sql"

	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

// Limit actual member replies per user turn. A model decision is internal
// bookkeeping. Every decision must dispatch work, finish, or ask the user.
const maxReplies = 20

type countRule struct {
	Order            []string
	Start, End, Step int
}

type assignment struct {
	Member   string `json:"member"`
	Task     string `json:"task"`
	Delivery string `json:"delivery,omitempty"`
}

// Only this schema is accepted from the private coordination turn. It cannot
// supply a profile, change permissions, open a new team, or edit the roster.
type decision struct {
	Action      string       `json:"action"`
	Assignments []assignment `json:"assignments"`
	Message     string       `json:"message"`
	Order       []string     `json:"order"`
	Start       *int         `json:"start"`
	End         *int         `json:"end"`
	Step        *int         `json:"step"`
}

func (r *planRun) initialize(ctx context.Context, tx *sql.Tx, roster []team.Member, ids []string, grant GrantKey) error {
	if len(ids) == 0 && r.Thread != "" {
		previous, err := latestRun(ctx, tx, r.Thread)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		for _, member := range previous.Members {
			ids = append(ids, member.ID)
		}
		if len(ids) == 0 {
			var last string
			if err = tx.QueryRowContext(ctx, `SELECT coalesce((SELECT member_id FROM task_runs WHERE thread=? ORDER BY seq DESC LIMIT 1),member_id) FROM jobs WHERE id=?`, r.Thread, r.Thread).Scan(&last); err != nil {
				return err
			}
			ids = []string{last}
		}
	}
	if len(ids) == 0 {
		for _, m := range roster {
			if !m.Removed {
				ids = append(ids, m.ID)
			}
		}
	}
	if len(ids) == 0 {
		return team.Invalid("团队还没有成员，请先添加成员")
	}
	if len(ids) > team.MaxMembers {
		return team.Invalid("请先选择有效的团队成员")
	}
	for _, id := range ids {
		m, ok := FindMember(roster, id)
		if !ok || m.Removed || m.ID != id {
			return team.Invalid("团队成员已变更，请重新指定参与成员")
		}
		if _, err := grant(m.Profile, ""); err != nil {
			return err
		}
		if _, exists := r.member(id); exists {
			return team.Invalid("duplicate participant")
		}
		r.Members = append(r.Members, m)
		if r.LeadID == "" || m.Seat == "lead" {
			r.LeadID = m.ID
		}
	}
	if len(r.Members) == 1 {
		text := r.Body
		if _, err := team.Text("task", text, team.TaskChars); err != nil {
			text = "Complete the full user request in collaboration.goal."
		}
		r.assign(r.Members[0], text, 1, false)
	} else {
		r.coordinate(0)
	}
	return nil
}

func (r *planRun) member(ref string) (participant, bool) {
	ref = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(ref), "@"))
	for _, m := range r.Members {
		if m.ID == ref {
			return m, true
		}
	}
	for _, m := range r.Members {
		if m.Name == ref {
			return m, true
		}
	}
	return participant{}, false
}

func (r *planRun) assign(m participant, text string, wave int, coordinating bool) {
	r.Steps = append(r.Steps, planStep{StepSpec: StepSpec{MemberID: m.ID, Text: text}, Profile: m.Profile,
		Status: "pending", Attempt: 1, Wave: wave, Coordinating: coordinating})
	r.Status = team.StatusRunning
}

func (r *planRun) coordinate(wave int) {
	leader, _ := r.member(r.LeadID)
	r.assign(leader, "Evaluate the original goal against the recorded replies and decide the next action.", wave, true)
}

func (r *planRun) ask(message string) {
	r.Status = "needs_reply"
	r.Note = message
}

func (r *planRun) pause(reason string) {
	last := &r.Steps[len(r.Steps)-1]
	last.Status, last.Error = team.StatusFailed, reason
	r.Status = "paused"
}

// Give the coordinator one chance to correct a premature dispatch or
// completion. A second decision without intervening work must not spin.
func (r *planRun) correct(missing []string, replies int) {
	reason := strings.Join(missing, "、")
	last := len(r.Steps) - 1
	r.Missing = missing
	if r.LastMissing == reason || replies >= maxReplies || last > 0 && r.Steps[last-1].Coordinating {
		r.pause("尚未完成：" + reason)
		return
	}
	r.LastMissing = reason
	r.coordinate(r.Steps[last].Wave + 1)
}

func decodeDecision(raw string) (decision, error) {
	var d decision
	if err := team.DecodeRequest(strings.NewReader(raw), &d); err != nil {
		return d, errors.New("协调器未返回有效的调度指令，请重试")
	}
	d.Message = strings.TrimSpace(d.Message)
	return d, nil
}

// A decision is consumed only after every root in the previous batch has
// settled. A crash either commits the new roots and progress together or neither.
func (r *planRun) next(ctx context.Context, tx *sql.Tx) error {
	last := r.Steps[len(r.Steps)-1]
	replies := 0
	for _, step := range r.Steps {
		if !step.Coordinating {
			replies++
		}
	}
	if len(r.Members) == 1 {
		if r.missingEvidence(); len(r.Missing) != 0 {
			r.pause(strings.Join(r.Missing, "、"))
			return nil
		}
		r.Status = team.StatusCompleted
		return nil
	}
	if !last.Coordinating && r.Count == nil {
		if replies >= 3 {
			stalled, err := r.noProgress(ctx, tx)
			if err != nil {
				return err
			}
			if stalled {
				r.ask("成员连续返回相同的结果。请补充目标或调整要求后继续。")
				return nil
			}
		}
		r.coordinate(last.Wave + 1)
		return nil
	}
	t, err := taskTx(ctx, tx, last.Root)
	if err != nil {
		return err
	}
	if t.Answer == nil || t.Answer.Result == nil || t.Answer.ResultTruncated {
		r.pause("该轮缺少完整回复，请重试")
		return nil
	}
	output := strings.TrimSpace(*t.Answer.Result)
	if r.Count != nil {
		r.advanceCount(replies, output)
		return nil
	}
	d, err := decodeDecision(output)
	if err != nil {
		r.pause(err.Error())
		return nil
	}
	switch d.Action {
	case "ask":
		if d.Message == "" {
			r.pause("缺少需要用户确认的问题，请重试")
			return nil
		}
		r.ask(d.Message)
	case "complete":
		r.missingEvidence()
		if len(r.Missing) > 0 {
			r.correct(r.Missing, replies)
			return nil
		}
		r.Status, r.Note = team.StatusCompleted, d.Message
	case "dispatch":
		if len(d.Assignments) == 0 || len(d.Assignments) > len(r.Members) {
			r.pause("协调器给出的成员分配无效，请重试")
			return nil
		}
		if replies+len(d.Assignments) > maxReplies {
			r.ask("已达到本次协作的轮次上限。请确认是否继续。")
			return nil
		}
		selected := make([]participant, 0, len(d.Assignments))
		for _, a := range d.Assignments {
			m, ok := r.member(a.Member)
			if !ok || slices.Contains(selected, m) {
				r.pause("协调器指定了重复或未参与的成员，请重试")
				return nil
			}
			if _, err = team.Text("assignment", a.Task, team.TaskChars); err != nil {
				r.pause("协调器给出的任务内容无效，请重试")
				return nil
			}
			if err := r.checkDelivery(m, a.Delivery); err != nil {
				r.correct([]string{err.Error()}, replies)
				return nil
			}
			selected = append(selected, m)
		}
		if err := r.checkWave(selected); err != nil {
			r.correct([]string{err.Error()}, replies)
			return nil
		}
		r.Missing = nil
		for i, m := range selected {
			r.assign(m, strings.TrimSpace(d.Assignments[i].Task), last.Wave+1, false)
			r.Steps[len(r.Steps)-1].Delivery = d.Assignments[i].Delivery
		}
	case "count":
		if r.CompletionPolicy != "free" || replies > 0 || !r.startCount(d) {
			r.pause("轮流报数的参与成员或数值范围无效，请重试")
		}
	default:
		r.pause("协调器返回了未知操作，请重试")
	}
	return nil
}

func (r *planRun) noProgress(ctx context.Context, tx *sql.Tx) (bool, error) {
	// Compare the last three results from the same member. Repeated values
	// from independent members do not imply a loop.
	last := r.Steps[len(r.Steps)-1]
	if last.Status != team.StatusCompleted {
		return false, nil
	}
	previous := ""
	matches := 0
	for i := len(r.Steps) - 1; i >= 0; i-- {
		s := r.Steps[i]
		if s.Coordinating || s.MemberID != last.MemberID || s.Status != team.StatusCompleted {
			continue
		}
		t, err := taskTx(ctx, tx, s.Root)
		if err != nil {
			return false, err
		}
		if t.Answer == nil || t.Answer.Result == nil || t.Answer.ResultTruncated {
			return false, nil
		}
		value := strings.TrimSpace(*t.Answer.Result)
		if matches > 0 && previous != value {
			return false, nil
		}
		previous = value
		matches++
		if matches == 3 {
			return true, nil
		}
	}
	return false, nil
}

// A bounded integer rotation is planned once and then checked against real
// member outputs. Neither the order nor the values come from the UI.
func (r *planRun) startCount(d decision) bool {
	if d.Start == nil || d.End == nil || d.Step == nil || *d.Step == 0 || len(d.Order) != len(r.Members) {
		return false
	}
	for _, v := range []int{*d.Start, *d.End, *d.Step} {
		if v < -1000000000 || v > 1000000000 {
			return false
		}
	}
	delta := *d.End - *d.Start
	if delta%*d.Step != 0 || delta / *d.Step < 0 {
		return false
	}
	rule := &countRule{Start: *d.Start, End: *d.End, Step: *d.Step}
	for _, ref := range d.Order {
		m, ok := r.member(ref)
		if !ok || slices.Contains(rule.Order, m.ID) {
			return false
		}
		rule.Order = append(rule.Order, m.ID)
	}
	r.Count = rule
	r.advanceCount(0, "")
	return true
}

func (r *planRun) advanceCount(replies int, output string) {
	rule := r.Count
	if replies > 0 {
		expected := rule.Start + (replies-1)*rule.Step
		got, err := strconv.Atoi(strings.Trim(output, " \t\r\n。.!！*`"))
		if err != nil || got != expected {
			r.pause(fmt.Sprintf("本轮应回复 %d，请重试该成员", expected))
			return
		}
		if got == rule.End {
			r.Status = team.StatusCompleted
			return
		}
	}
	if replies >= maxReplies {
		r.ask("已达到本次协作的轮次上限。请确认是否继续。")
		return
	}
	m, _ := r.member(rule.Order[replies%len(rule.Order)])
	text := fmt.Sprintf("轮到你报数。本轮只回复数字 %d，由协调器安排下一位成员。", rule.Start+replies*rule.Step)
	r.assign(m, text, replies+1, false)
}
