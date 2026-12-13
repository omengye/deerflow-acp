package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

type ThreadInfo struct {
	Version    string `json:"version"`
	Root       string `json:"root"`
	TeamID     string `json:"teamId"`
	Title      string `json:"title"`
	MemberID   string `json:"memberId"`
	MemberName string `json:"memberName"`
	Status     string `json:"status"`
	UpdatedAt  string `json:"updatedAt"`
}

type Turn struct {
	ID            string   `json:"id"`
	MemberIDs     []string `json:"memberIds,omitempty"`
	Body          string   `json:"body"`
	Planning      bool     `json:"planning,omitempty"`
	PlanningSince string   `json:"planningSince,omitempty"`
	WaitReason    string   `json:"waitReason,omitempty"`
	Note          string   `json:"note,omitempty"`
	Status        string   `json:"status"`
	Steps         []Stage  `json:"steps"`
}

type Stage struct {
	Index          int        `json:"index"`
	Coordinating   bool       `json:"coordinating,omitempty"`
	RestartProfile string     `json:"restartProfile,omitempty"`
	CanSkip        bool       `json:"canSkip,omitempty"`
	MemberID       string     `json:"memberId"`
	Text           string     `json:"text"`
	Status         string     `json:"status"`
	Attempt        int        `json:"attempt"`
	Error          string     `json:"error,omitempty"`
	Task           *team.Task `json:"task,omitempty"`
}

// One indexed query for the sidebar. Older user roots are conversations in
// their own right, including when a follow-up was added after the upgrade.
func (s *Store) Threads(ctx context.Context) ([]ThreadInfo, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT j.id,j.team_id,COALESCE(t.title,substr(j.text,1,80)),
        coalesce(r.member_id,j.member_id),coalesce(m.name,''),
        coalesce(r.status,CASE
            WHEN EXISTS(SELECT 1 FROM jobs x WHERE x.team_id=j.team_id AND x.root=j.id AND x.status='waiting_input') THEN 'waiting_input'
            WHEN EXISTS(SELECT 1 FROM jobs x WHERE x.team_id=j.team_id AND x.root=j.id AND x.status='blocked') THEN 'blocked'
            WHEN EXISTS(SELECT 1 FROM jobs x WHERE x.team_id=j.team_id AND x.root=j.id AND x.status NOT IN ('completed','failed','cancelled')) THEN 'running'
            ELSE (SELECT x.status FROM jobs x WHERE x.team_id=j.team_id AND x.root=j.id AND x.scope_id=j.scope_id ORDER BY x.completed_at DESC,x.seq DESC LIMIT 1) END),
        coalesce(r.updated_at,j.completed_at,j.created_at) AS activity,coalesce(r.id,'')
        FROM jobs j LEFT JOIN thread_titles t ON t.root=j.id
        LEFT JOIN task_runs r ON r.seq=(SELECT max(seq) FROM task_runs WHERE thread=j.id)
        LEFT JOIN members m ON m.team_id=j.team_id AND m.id=coalesce(r.member_id,j.member_id)
        WHERE j.id=j.root AND (r.id IS NOT NULL OR NOT EXISTS(SELECT 1 FROM run_roots WHERE root=j.id))
        ORDER BY activity DESC,j.seq DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	threads := []ThreadInfo{}
	for rows.Next() {
		var t ThreadInfo
		var runID string
		if err = rows.Scan(&t.Root, &t.TeamID, &t.Title, &t.MemberID, &t.MemberName, &t.Status, &t.UpdatedAt, &runID); err != nil {
			return nil, err
		}
		t.Version = team.Identity(t.Root, t.Title, runID)
		t.Title = strings.Join(strings.Fields(t.Title), " ")
		threads = append(threads, t)
	}
	return threads, rows.Err()
}

// Per-job verification belongs to the standalone task CLI. Chat turns advance
// on member replies and never require an acceptance form.
func chatTask(t team.Task) *team.Task {
	t.Policy.Acceptance, t.Policy.Evidence, t.Policy.ArtifactSHA256 = "", "", ""
	return &t
}

func (s *Store) Timeline(ctx context.Context, thread string) ([]Turn, error) {
	turns := []Turn{}
	err := s.tx(ctx, func(tx *sql.Tx) error {
		original, err := threadJob(ctx, tx, thread, "")
		if err != nil {
			return err
		}
		var owned bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM run_roots WHERE root=?)`, thread).Scan(&owned); err != nil {
			return err
		}
		if !owned {
			t, err := taskTx(ctx, tx, thread)
			if err != nil {
				return err
			}
			status := t.Status
			if t.Unfinished > 0 && team.Terminal(status) {
				status = team.StatusRunning
			}
			step := Stage{MemberID: t.MemberID, Text: original.Text, Status: status, Attempt: 1, Task: chatTask(t)}
			if t.Answer != nil {
				step.Error = t.Answer.Error
			}
			turns = append(turns, Turn{Body: original.Text, MemberIDs: []string{original.MemberID}, Status: status, Steps: []Stage{step}})
		}
		data, err := stringRows(ctx, tx, `SELECT data FROM task_runs WHERE thread=? ORDER BY seq`, thread)
		if err != nil {
			return err
		}
		for _, raw := range data {
			var r planRun
			if err = json.Unmarshal([]byte(raw), &r); err != nil {
				return err
			}
			turn := Turn{ID: r.ID, Body: r.Body, Status: r.Status, Note: r.Note, Steps: []Stage{}}
			// A participant may have no public step, including the coordinator.
			for _, member := range r.Members {
				turn.MemberIDs = append(turn.MemberIDs, member.ID)
			}
			if len(turn.MemberIDs) == 0 && len(r.Steps) > 0 {
				turn.MemberIDs = []string{r.Steps[0].MemberID}
			}
			for index, step := range r.Steps {
				stage := Stage{Index: index, MemberID: step.MemberID, Text: step.Text, Status: step.Status, Attempt: step.Attempt, Error: step.Error}
				if step.Status == team.StatusFailed && step.Error == team.DesktopMCPDenied {
					stage.RestartProfile = step.Profile
				}
				if step.Coordinating {
					// Surface connection state, never the private prompt or decision.
					if (step.Status == team.StatusFailed && r.Status == "paused") || step.Status == team.StatusBlocked {
						stage.Coordinating, stage.Text = true, ""
						turn.Steps = append(turn.Steps, stage)
					} else if !team.Terminal(step.Status) && r.Status != team.StatusCancelling {
						turn.Planning = true
						if step.Root != "" {
							if err := tx.QueryRowContext(ctx, `SELECT created_at,error FROM jobs WHERE id=?`, step.Root).Scan(&turn.PlanningSince, &turn.WaitReason); err != nil && !errors.Is(err, sql.ErrNoRows) {
								return err
							}
						}
					}
					continue
				}
				stage.CanSkip = r.Count == nil
				if step.Root != "" {
					task, err := taskTx(ctx, tx, step.Root)
					if err != nil {
						return err
					}
					stage.Task = chatTask(task)
					if !team.Terminal(stage.Status) && stage.Status != "skipped" {
						stage.Status, stage.Error = stageResult(task)
					}
				}
				turn.Steps = append(turn.Steps, stage)
			}
			turns = append(turns, turn)
		}
		return nil
	})
	return turns, err
}

func runForRoot(ctx context.Context, q querier, root string) (planRun, error) {
	return readRun(q.QueryRowContext(ctx, `SELECT data FROM task_runs r JOIN run_roots m ON m.run_id=r.id WHERE m.root=?`, root))
}

// The batch boundary is persisted before jobs are admitted, so even a fast
// member cannot affect what another member in the same batch sees.
func (s *Store) FillPlanContext(ctx context.Context, root string, shared *team.Context) error {
	current, err := runForRoot(ctx, s.db, root)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var active *planStep
	for i := range current.Steps {
		if current.Steps[i].Root == root {
			active = &current.Steps[i]
			break
		}
	}
	if active == nil {
		return team.Invalid("该轮已被替换")
	}
	if len(current.Members) > 0 {
		info := &team.Collaboration{Goal: current.Body, Coordinating: active.Coordinating}
		for _, m := range current.Members {
			info.Members = append(info.Members, m.Name)
		}
		shared.Collaboration = info
	}
	var prior []planStep
	prev, err := readRun(s.db.QueryRowContext(ctx, `SELECT data FROM task_runs WHERE thread=? AND seq<(SELECT seq FROM task_runs WHERE id=?) ORDER BY seq DESC LIMIT 1`, current.Thread, current.ID))
	if err == nil {
		if shared.Collaboration != nil {
			shared.Collaboration.PreviousGoal, _ = team.Truncate(prev.Body, team.TaskChars)
			shared.Collaboration.PreviousNote = prev.Note
		}
		for _, step := range prev.Steps {
			if !step.Coordinating {
				prior = append(prior, step)
			}
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	} else if current.Thread != current.Steps[0].Root {
		// Old conversations created before task_runs have an unowned root.
		_, err = runForRoot(ctx, s.db, current.Thread)
		if errors.Is(err, sql.ErrNoRows) {
			j, err := jobTx(ctx, s.db, current.Thread)
			if err != nil {
				return err
			}
			prior = append(prior, planStep{StepSpec: StepSpec{MemberID: j.MemberID, Text: j.Text}, Root: j.ID, Status: team.StatusCompleted})
		} else if err != nil {
			return err
		}
	}
	earlier := len(prior)
	for _, step := range current.Steps {
		if step.Root == root {
			break
		}
		if step.Coordinating {
			continue
		}
		if step.Wave < active.Wave || (len(current.Members) == 0 && current.Mode == "sequence") {
			prior = append(prior, step)
		}
	}
	for i, step := range prior {
		item := team.PreviousResult{MemberID: step.MemberID, Status: step.Status, Earlier: i < earlier}
		item.Request, item.Truncated = team.Truncate(step.Text, 1000)
		if step.Status == team.StatusCompleted && step.Root != "" {
			t, err := taskTx(ctx, s.db, step.Root)
			if err != nil {
				return err
			}
			if t.Unfinished != 0 || t.Status != team.StatusCompleted || t.Answer == nil {
				continue
			}
			answer, err := s.Output(ctx, t.Answer.ID)
			if err != nil {
				return err
			}
			value, truncated := team.Truncate(answer, team.ContextBytes/len(prior))
			item.Answer, item.Truncated = value, item.Truncated || truncated
		}
		shared.Previous = append(shared.Previous, item)
	}
	return nil
}
