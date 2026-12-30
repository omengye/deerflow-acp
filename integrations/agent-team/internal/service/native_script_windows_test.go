package service_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/config"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/service"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/store"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

// Use a real ACP binding and coordinator. Only the model is scripted. The
// reviewed command must carry the current script from this member's workspace;
// presenting a local output must not require a second model verdict.
func TestNativeTeamAutoScriptAndOutput(t *testing.T) {
	const script = "Write-Output 'team-script-ok'\n"
	var reviews atomic.Int32
	cfg, st := nativeFixture(t, "team-auto-script", `  custom_agents:
    verifier:
      usage: team_only
      description: Check local output
      system_prompt: Verify the project and present the report
      tools: [read_file, execute, present_files]
    lister:
      usage: team_only
      description: List project entries
      system_prompt: Check the project
      tools: [list_directory, execute]
sandbox:
  provider: local
  allow_host_bash: true
`, func(system, user, _ string) {
		if !strings.Contains(system, "independent permission reviewer") {
			return
		}
		reviews.Add(1)
		var evidence struct {
			Team struct {
				ExecutionKind, PermissionCeiling string
				ReadWorkspace                    bool
			} `json:"team_scope"`
			Operations []struct {
				Tool    string
				Scripts map[string]string
			}
		}
		if json.Unmarshal([]byte(user), &evidence) != nil || evidence.Team.ExecutionKind != "work" ||
			evidence.Team.PermissionCeiling != "auto" || !evidence.Team.ReadWorkspace ||
			len(evidence.Operations) != 1 || evidence.Operations[0].Tool != "execute" ||
			evidence.Operations[0].Scripts["check.ps1"] != script {
			t.Error("review did not contain exactly the granted command and verified script")
		}
	})
	p := nativeShellProfile(t, cfg, config.PermissionAuto)
	if err := os.MkdirAll(filepath.Join(p.Workspace, ".deerflow", "outputs"), 0700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"check.ps1": script, ".deerflow/outputs/report.txt": "verified"} {
		if err := os.WriteFile(filepath.Join(p.Workspace, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	srv := service.New(cfg, st, nil, nil)
	srv.Poll, srv.Tick, srv.PlanEvery = 50*time.Millisecond, 50*time.Millisecond, 50*time.Millisecond
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()
	defer func() { cancel(); <-done }()
	runner := func(role string) func(string) team.Job {
		t.Helper()
		tm, err := st.CreateTeam(ctx, "auto-"+role, role, "Verify a report", []store.NewMember{{Name: role, Profile: "member", Role: role}})
		if err != nil {
			t.Fatal(err)
		}
		ms, err := st.Members(ctx, tm.ID)
		if err != nil || len(ms) != 1 {
			t.Fatalf("members: %v %v", ms, err)
		}
		ids := []string{ms[0].ID}
		return func(body string) team.Job {
			t.Helper()
			prepared, err := service.Preflight(ctx, cfg, ms, store.RunInput{Approval: "auto", MemberIDs: ids, Inherit: true, Policy: "free"}, true)
			if err != nil {
				t.Fatal(err)
			}
			g := prepared[ids[0]].Work.RoleGrant
			wantTools := []string{"execute"}
			if role == "verifier" {
				wantTools = append(wantTools, "present_files")
			}
			if g == nil || !g.Reads() || len(g.ExtraTools) != len(wantTools) || !slices.Contains(g.ExtraTools, "execute") || slices.Contains(g.ExtraTools, "present_files") != (role == "verifier") {
				t.Fatalf("unexpected inherited grant: %+v", g)
			}
			root, err := st.Collaborate(ctx, tm.ID, "", body, store.CollaborationRequest{Approval: "auto", MemberIDs: ids, Body: body, Prepared: prepared, VerifiedRevision: tm.Revision}, cfg.GrantKey)
			if err != nil {
				t.Fatal(err)
			}
			for {
				j, e := st.Job(ctx, root)
				if e != nil {
					t.Fatal(e)
				}
				if j.Status == team.StatusWaitingInput || team.Terminal(j.Status) || j.Status == team.StatusBlocked {
					return j
				}
				select {
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				case <-time.After(80 * time.Millisecond):
				}
			}
		}
	}
	run := runner("verifier")
	j := run("team-auto-script")
	if j.Status != team.StatusCompleted || j.ApprovalVersion != 0 || !strings.Contains(result(j), "Team report ready") || reviews.Load() != 1 {
		t.Fatalf("status %s, reviews %d: %s %.300s %.300s", j.Status, reviews.Load(), j.Error, result(j), j.Permission)
	}
	// A new task with the same read_file and execute grants can review the
	// file directly, but must get its own one-shot decision.
	j = run("team-auto-unread")
	if j.Status != team.StatusCompleted || j.ApprovalVersion != 0 || !strings.Contains(result(j), "Reviewed existing script") || reviews.Load() != 2 {
		t.Fatalf("unread script status %s, reviews %d: %s %.300s", j.Status, reviews.Load(), j.Error, j.Permission)
	}
	// Listing names counts as a workspace read grant, but does not grant
	// the right to send an existing script's contents to the reviewer.
	j = runner("lister")("team-auto-unread")
	if j.Status != team.StatusWaitingInput || reviews.Load() != 2 {
		t.Fatalf("list-only role status %s, reviews %d: %s %.300s", j.Status, reviews.Load(), j.Error, j.Permission)
	}
}
