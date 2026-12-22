package service_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/service"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/store"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

// Both the coordinator and ACP connection are replaced at an approval
// boundary. The only mutable input is the daemon's published role catalog.
func TestNativeTeamRoleRecovery(t *testing.T) {
	cfg, st := nativeFixture(t, "Written after restart.", `  custom_agents:
    author:
      description: Write the approved file
      usage: team_only
      system_prompt: Write only the requested target
      tools: [read_file, write_file]
      skills: []
    observer:
      description: Read files
      usage: team_only
      system_prompt: Review only
      tools: [read_file]
      skills: []
`)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	p := cfg.Profiles["member"]
	dial, crash := nativeGateway(t, cfg)
	tm, err := st.CreateTeam(ctx, "recovery", "Recovery", "Approval boundary", []store.NewMember{{Name: "A", Profile: p.Name, Role: "author"}})
	if err != nil {
		t.Fatal(err)
	}
	key, err := team.ArtifactKey(p.Workspace, "restarted.txt")
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(p.Workspace, "restarted.txt")
	db := readOnlyDatabase(t, cfg.Database)
	start := func() func() {
		s := service.New(cfg, st, dial, nil)
		s.Tick, s.Poll = 50*time.Millisecond, 50*time.Millisecond
		stop, now := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); _ = s.Serve(stop, ctx) }()
		return func() {
			now()
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
	}
	publish := func(before, after string) {
		raw, err := os.ReadFile(p.Config)
		if err != nil {
			t.Fatal(err)
		}
		next := []byte(strings.Replace(string(raw), before, after, 1))
		if string(next) == string(raw) {
			t.Fatal("missing fixture role")
		}
		if err = os.WriteFile(p.Config, next, 0600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(ctx, p.Bridge, "--manage", "--config", p.Config, "--runtime-dir", p.RuntimeDir)
		cmd.Stdin = strings.NewReader(fmt.Sprintf(`{"operation":"roles.reload","expectedAppliedRevision":"%x","savedRevision":"%x"}`, sha256.Sum256(raw), sha256.Sum256(next)))
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), `"ok":true`) {
			t.Fatalf("role reload: %v %.600s", err, out)
		}
	}
	wait := func(id string, version int64, terminal bool) team.Job {
		t.Helper()
		for {
			j, err := st.Job(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if j.Status == team.StatusBlocked {
				t.Fatalf("blocked %s", j.Error)
			}
			if team.Terminal(j.Status) || (!terminal && j.Status == team.StatusWaitingInput && j.ApprovalVersion > version) {
				return j
			}
			select {
			case <-ctx.Done():
				t.Fatalf("timed out %s %s", j.Status, j.Error)
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
	stop := start()
	defer func() { stop() }()
	for i, change := range []struct {
		name, from, to string
		restart, valid bool
	}{
		{"prompt-reconnect", "requested target", "one approved file", true, false},
		{"prompt-live", "requested target", "approved target", false, false},
		{"tools-live", "tools: [read_file, write_file]", "tools: [write_file]", false, false},
		{"skills-live", "      skills: []\n    observer:", "    observer:", false, false},
		{"usage-live", "usage: team_only", "usage: subagent_only", false, false},
		{"missing-live", "    author:", "    renamed:", false, false},
		{"unrelated", "Review only", "Review independently", true, true},
	} {
		job, _, err := st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "restart-write", RequestKey: fmt.Sprintf("revision-%d", i), Access: "edit", Target: "restarted.txt", WriteKey: key})
		if err != nil {
			t.Fatal(err)
		}
		job = wait(job.ID, 0, false)
		if job.Status != team.StatusWaitingInput {
			t.Fatalf("precondition %s %s", job.Status, job.Error)
		}
		if change.restart {
			crash()
			stop()
		}
		publish(change.from, change.to)
		if change.restart {
			stop = start()
		}
		if change.valid {
			resumed := wait(job.ID, job.ApprovalVersion, false)
			if resumed.Status != team.StatusWaitingInput || resumed.RunID != job.RunID || resumed.SessionID != job.SessionID {
				t.Fatalf("wrong resumed run %s %s", resumed.Status, resumed.Error)
			}
			if _, err = st.Decide(ctx, job.ID, "allow_once", job.ApprovalVersion); err == nil {
				t.Fatal("stale approval accepted")
			}
			job = resumed
		}
		if !change.restart || change.valid {
			if _, err = st.Decide(ctx, job.ID, "allow_once", job.ApprovalVersion); err != nil {
				t.Fatal(err)
			}
		}
		completed := wait(job.ID, 0, true)
		data, readErr := os.ReadFile(target)
		var held, pending, sent int
		err = db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM workspace_leases WHERE job_id=?),(SELECT count(*) FROM team_approvals WHERE job_id=? AND state='waiting'),(SELECT count(*) FROM team_approvals WHERE job_id=? AND state='sending:allow_once')`, job.ID, job.ID, job.ID).Scan(&held, &pending, &sent)
		if err != nil || held != 0 || pending != 0 {
			t.Fatalf("remaining lease=%d approval=%d err=%v", held, pending, err)
		}
		t.Logf("case %s status=%s grants=%d pending=%d leases=%d", change.name, completed.Status, sent, pending, held)
		if !change.valid {
			if completed.Status != team.StatusFailed || !strings.Contains(completed.Error, "role_changed") || !os.IsNotExist(readErr) || sent != 0 {
				t.Fatalf("role change: %s %q write=%v", completed.Status, completed.Error, readErr)
			}
			publish(change.to, change.from)
		} else if completed.Status != team.StatusCompleted || readErr != nil || string(data) != "after restart" || sent != 1 {
			t.Fatalf("unrelated role: %s %q write=%v", completed.Status, completed.Error, readErr)
		}
	}
}
