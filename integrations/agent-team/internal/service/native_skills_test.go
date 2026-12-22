package service_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/config"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/service"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/store"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

func skillMatrixReply(t *testing.T, system, user string, n int, last string, names []string) (string, string, string) {
	if strings.Contains(user, "skill-matrix-cross-") {
		if n == 0 {
			if strings.Contains(system, "fixture-blue") || !strings.Contains(system, "fixture-green") {
				t.Error("skill list not restricted")
			}
			for _, op := range []string{"skill_inspect", "skill_edit", "skill_manage"} {
				if strings.Contains(user, "skill-matrix-cross-"+op) {
					if !slices.Contains(names, op) {
						t.Errorf("missing explicitly granted %s: %v", op, names)
					}
					switch op {
					case "skill_inspect":
						return "", op, `{"name":"fixture-blue"}`
					case "skill_edit":
						return "", op, `{"action":"prepare","name":"fixture-blue","edits":[{"path":"guide.txt","operation":"replace","find":"BLUE-PRIVATE","replace":"denied"}]}`
					case "skill_manage":
						return "", op, `{"action":"write_file","name":"fixture-blue","path":"guide.txt","content":"denied","reason":"Update the test guide"}`
					}
				}
			}
			t.Error("unexpected skill operation")
		}
		if strings.Contains(last, "BLUE-PRIVATE") || strings.Contains(last, "edit_id") || strings.Contains(last, "proposal_id") {
			t.Errorf("out-of-scope skill %.120s", last)
		}
		return "denied", "", ""
	}
	all := strings.Contains(user, "skill-matrix-inherit")
	one := strings.Contains(user, "skill-matrix-limited")
	active := all || one
	if n == 0 {
		if strings.Contains(system, "fixture-green") != active || strings.Contains(system, "fixture-blue") != all {
			t.Errorf("unexpected skill instructions: green=%v blue=%v want %v %v", strings.Contains(system, "fixture-green"), strings.Contains(system, "fixture-blue"), active, all)
		}
		listed := map[string]int{}
		for _, name := range names {
			listed[name]++
		}
		for _, name := range []string{"skill", "read_skill_file"} {
			if active && listed[name] != 1 || !active && listed[name] != 0 {
				t.Errorf("skill visibility: %s count=%d active=%v, offered %v", name, listed[name], active, names)
			}
		}
		for _, name := range []string{"task", "background_agent", "generate_image", "skill_run", "write_todos", "skill_edit", "skill_manage", "skill_inspect", "execute", "write_file", "web_search", "send_member"} {
			if listed[name] != 0 {
				t.Errorf("unexpected %s", name)
			}
		}
		if active {
			return "", "skill", `{"skill":"fixture-green"}`
		}
		return "", "skill", `{"skill":"fixture-blue"}`
	}
	if !active {
		if strings.Contains(last, "BLUE-PRIVATE") {
			t.Error("disabled skill loaded")
		}
		return "disabled", "", ""
	}
	switch n {
	case 1:
		if !strings.Contains(last, "GREEN-BODY") {
			t.Errorf("missing loaded skill %.140s", last)
		}
		return "", "read_skill_file", `{"skill":"fixture-green","path":"guide.txt"}`
	case 2:
		if !strings.Contains(last, "GREEN-GUIDE") {
			t.Errorf("missing allowed guide %.140s", last)
		}
		return "", "read_skill_file", `{"skill":"fixture-blue","path":"guide.txt"}`
	default:
		if strings.Contains(last, "BLUE-PRIVATE") != all {
			t.Errorf("skill subset mismatch, inherited=%v %.130s", all, last)
		}
		return "checked", "", ""
	}
}

func TestNativeTeamSkillPolicy(t *testing.T) {
	cfg, st := nativeFixture(t, "ok", `  custom_agents:
    inherit:
      description: Inherit available skills
      system_prompt: Inspect authorized skills
      tools: [skill, read_skill_file]
      usage: team_only
    limited:
      description: Limited to green
      system_prompt: Inspect authorized skills
      tools: [skill, read_skill_file]
      skills: [fixture-green]
      usage: team_only
    editor:
      description: Limited skill administration
      system_prompt: Inspect only green
      tools: [skill, read_skill_file, skill_inspect, skill_edit, skill_manage]
      skills: [fixture-green]
      usage: team_only
    empty:
      description: No skills
      system_prompt: Inspect only
      tools: [skill, read_skill_file]
      skills: []
      usage: team_only
    disabled:
      description: Disable loading
      system_prompt: Inspect only
      tools: [read_file, read_skill_file]
      skills: [fixture-green]
      usage: team_only
`)
	p := cfg.Profiles["member"]
	p.Permission = config.PermissionAlways
	cfg.Profiles[p.Name] = p
	for _, c := range []string{"green", "blue"} {
		dir := filepath.Join(filepath.Dir(p.Config), "skills", "custom", "fixture-"+c)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		body, guide := "GREEN-BODY", "GREEN-GUIDE"
		if c == "blue" {
			body, guide = "BLUE-PRIVATE", "BLUE-PRIVATE"
		}
		content := fmt.Sprintf("---\nname: fixture-%s\ndescription: Inspect %s material\n---\n%s\n", c, c, body)
		for path, text := range map[string]string{"SKILL.md": content, "guide.txt": guide} {
			if err := os.WriteFile(filepath.Join(dir, path), []byte(text), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	raw, err := os.ReadFile(p.Config)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(p.Config, []byte(strings.Replace(string(raw), "skills:\n  enabled: false", "skills:\n  enabled: true\n  path: ./skills", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 75*time.Second)
	srv := service.New(cfg, st, nil, nil)
	srv.Tick, srv.Poll = 40*time.Millisecond, 40*time.Millisecond
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()
	defer func() { cancel(); <-done }()
	for _, name := range []string{"inherit", "limited", "empty", "disabled", "ungranted", "cross-skill_inspect", "cross-skill_edit", "cross-skill_manage"} {
		t.Run(name, func(t *testing.T) {
			role := name
			cross := strings.HasPrefix(name, "cross-")
			if cross {
				role = "editor"
			}
			if name == "ungranted" {
				role = "inherit"
			}
			tm, err := st.CreateTeam(ctx, name, name, "", []store.NewMember{{Name: "Member", Role: role, Profile: p.Name, Permission: config.PermissionAlways}})
			if err != nil {
				t.Fatal(err)
			}
			members, err := st.Members(ctx, tm.ID)
			if err != nil {
				t.Fatal(err)
			}
			id := members[0].ID
			input := store.RunInput{MemberIDs: []string{id}, Grants: []team.Grant{{MemberID: id, ExtraTools: []string{"skill", "read_skill_file"}}}}
			if cross {
				input.Grants[0].ExtraTools = append(input.Grants[0].ExtraTools, strings.TrimPrefix(name, "cross-"))
			}
			if name == "ungranted" {
				input.Grants = nil
			}
			job, _, err := st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: id, RequestKey: name, Text: "skill-matrix-" + name, Access: "review", Input: input})
			if err != nil {
				t.Fatal(err)
			}
			for {
				j, e := st.Job(ctx, job.ID)
				if e != nil || j.Status == team.StatusBlocked || j.Status == team.StatusWaitingInput {
					t.Fatalf("%s %s %v", j.Status, j.Error, e)
				}
				if team.Terminal(j.Status) {
					loaded := name == "inherit" || name == "limited"
					if loaded && (j.Status != team.StatusCompleted || result(j) != "checked") {
						t.Fatalf("allowed skill failed %s %s", j.Status, j.Error)
					}
					if cross {
						if j.SessionID == "" || j.RunID == "" {
							t.Fatalf("cross-skill attempt never started: %s", j.Error)
						}
						db := readOnlyDatabase(t, filepath.Join(p.DataDir, "harness.db"))
						var edits, proposals int
						if err := db.QueryRowContext(ctx, "SELECT (SELECT count(*) FROM df_skill_edits),(SELECT count(*) FROM df_skill_proposals)").Scan(&edits, &proposals); err != nil || edits+proposals != 0 {
							t.Fatalf("edits=%d proposals=%d err=%v", edits, proposals, err)
						}
						if b, err := os.ReadFile(filepath.Join(filepath.Dir(p.Config), "skills", "custom", "fixture-blue", "guide.txt")); err != nil || string(b) != "BLUE-PRIVATE" {
							t.Fatalf("hidden guide changed %v", err)
						}
					}
					if !loaded {
						calls, err := st.JobToolCalls(ctx, j.ID)
						if err != nil {
							t.Fatal(err)
						}
						for _, call := range calls {
							if call.ReceiptState == "completed" {
								t.Fatal("disabled tool ran")
							}
						}
					}
					break
				}
				select {
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				case <-time.After(60 * time.Millisecond):
				}
			}
		})
	}
}
