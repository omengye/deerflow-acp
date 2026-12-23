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
	Approval         string   `json:"approval,omitempty"`
	LeadID           string   `json:"leadId,omitempty"`
	CompletionPolicy string   `json:"completionPolicy,omitempty"`
	Missing          []string `json:"missing,omitempty"`
	ID               string   `json:"id"`
	MemberIDs        []string `json:"memberIds,omitempty"`
	Body             string   `json:"body"`
	Planning         bool     `json:"planning,omitempty"`
	PlanningSince    string   `json:"planningSince,omitempty"`
	WaitReason       string   `json:"waitReason,omitempty"`
	Note             string   `json:"note,omitempty"`
	Status           string   `json:"status"`
	Steps            []Stage  `json:"steps"`
}

type Stage struct {
	Effective      *acp.Effective `json:"effectiveConfig,omitempty"`
	Purpose        string         `json:"stepPurpose,omitempty"`
	Wave           int            `json:"wave"`
	Artifact       string         `json:"artifactRevision,omitempty"`
	Evidence       *Evidence      `json:"evidence,omitempty"`
	Grant          *team.Grant    `json:"grant,omitempty"`
	PolicyRevision int64          `json:"policyRevision,omitempty"`
	Member         *team.Member   `json:"participant,omitempty"`
	Index          int            `json:"index"`
	Coordinating   bool           `json:"coordinating,omitempty"`
	RestartProfile string         `json:"restartProfile,omitempty"`
	CanSkip        bool           `json:"canSkip,omitempty"`
	MemberID       string         `json:"memberId"`
	Text           string         `json:"text"`
	Status         string         `json:"status"`
	Attempt        int            `json:"attempt"`
	Error          string         `json:"error,omitempty"`
	Task           *team.Task     `json:"task,omitempty"`
}

// The sidebar includes direct requests and collaboration threads.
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
			turn := Turn{Approval: r.Input.Approval, LeadID: r.LeadID, CompletionPolicy: r.CompletionPolicy, Missing: r.Missing, ID: r.ID, Body: r.Body, Status: r.Status, Note: r.Note, Steps: []Stage{}}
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
				stage.CanSkip = r.Count == nil && r.purpose(step.MemberID) == "work"
				stage.Wave = step.Wave
				stage.Purpose = step.Purpose
				stage.Artifact = step.Artifact
				if step.Evidence.ResultID != "" {
					proof := step.Evidence
					proof.Workspace = ""
					stage.Evidence = &proof
				}
				if step.Root != "" {
					sc, err := scopeTx(ctx, tx, step.Root)
					if err != nil {
						return err
					}
					if sc.Binding.Valid {
						stage.Effective = &sc.Binding.Effective
					}
					stage.Grant = &sc.Grant
					stage.PolicyRevision = sc.Revision
					stage.Member = &sc.Member
				}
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
	return s.PlanContextPage(ctx, root, shared, 0, team.ContextBytes)
}

// Cursor counts references from the newest end of this immutable earlier-wave set.
func (s *Store) PlanContextPage(ctx context.Context, root string, shared *team.Context, cursor, budgetBytes int) error {
	if cursor < 0 {
		return team.Invalid("invalid context cursor")
	}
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
		info := &team.Collaboration{Goal: current.Body, Coordinating: active.Coordinating, Lead: current.LeadID, Purpose: active.Purpose, Policy: current.CompletionPolicy, Missing: current.Missing, RoleSlots: map[string]string{}}
		info.Delivery = active.Delivery
		if active.Artifact != "" {
			if a := current.latestArtifact(); a != nil && a.Artifact == active.Artifact {
				info.Artifact = a.Artifact
				info.Evidence = a.Evidence.refs()
				if a.Delivery == "text" {
					info.Delivery = "text"
				}
			}
		}
		if !active.Coordinating {
			sc, err := scopeTx(ctx, s.db, root)
			if err != nil {
				return err
			}
			shared.Grant = &sc.Grant
		}
		for _, m := range current.Members {
			info.Members = append(info.Members, m.Name)
			if m.Slot != "" {
				info.RoleSlots[m.Slot] = m.Name
			}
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
		// A direct request may start a thread.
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
		if step.Wave < active.Wave {
			prior = append(prior, step)
		}
	}
	answers := []string{}
	for i, step := range prior {
		if step.Status == "skipped" && active.Coordinating {
			shared.Previous = append(shared.Previous, team.PreviousResult{Status: "skipped", MemberID: step.MemberID, Wave: step.Wave, Attempt: step.Attempt})
			answers = append(answers, "")
			continue
		}
		if step.Status != team.StatusCompleted || step.Root == "" {
			continue
		}
		item := team.PreviousResult{Verdict: step.Evidence.Verdict, MemberID: step.MemberID, Status: step.Status, Earlier: i < earlier, Attempt: step.Attempt, Wave: step.Wave, Revision: step.Artifact}
		item.Request, item.RequestTruncated = team.Truncate(step.Text, 160)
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
			if !item.Earlier {
				item.ResultJobID = t.Answer.ID
			}
			item.TotalBytes = len(answer)
			if item.Earlier {
				answer, item.Truncated = team.Truncate(answer, 500)
			}
			answers = append(answers, answer)
		}
		shared.Previous = append(shared.Previous, item)
	}
	if cursor > 0 {
		if cursor >= len(answers) {
			return team.Invalid("invalid context cursor")
		}
		answers = answers[:len(answers)-cursor]
		shared.Previous = shared.Previous[:len(answers)]
	}
	total := len(answers)
	// Reserve space for references before sharing the remaining serialized bytes.
	for len(shared.Previous) > 0 && team.JSONSize(shared) > budgetBytes-512 {
		shared.Previous = shared.Previous[1:]
		answers = answers[1:]
	}
	if len(answers) < total {
		if len(answers) == 0 {
			return team.Invalid("context budget too small for a result reference")
		}
		shared.NextCursor = cursor + len(answers)
	}
	for i := range shared.Previous {
		item := &shared.Previous[i]
		budget := (budgetBytes - 256 - team.JSONSize(shared)) / (len(shared.Previous) - i)
		for limit := min(len(answers[i]), max(0, budget)); limit > 0; limit /= 2 {
			value, _ := team.Truncate(answers[i], limit)
			if team.JSONSize(value) <= budget {
				item.Answer = value
				break
			}
		}
		item.Truncated = item.Truncated || len(item.Answer) < item.TotalBytes
	}
	if team.JSONSize(shared) > budgetBytes {
		return team.Invalid("collaboration context exceeds budget")
	}
	return nil
}
