package service_test

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/acp"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/config"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/service"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/store"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

func readOnlyDatabase(t *testing.T, path string) *sql.DB {
	t.Helper()
	path = filepath.ToSlash(path)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	u := url.URL{Scheme: "file", Path: path}
	db, err := sql.Open("sqlite", u.String()+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func assertNoPersonalCapture(t *testing.T, data string) {
	t.Helper()
	db := readOnlyDatabase(t, filepath.Join(data, "harness.db"))
	for _, table := range []string{"harness_learning_inputs", "memory_inputs", "memory_jobs", "df_skill_task_oracles"} {
		var n int
		if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM "+table).Scan(&n); err != nil || n != 0 {
			t.Fatalf("unexpected %s rows %d %v", table, n, err)
		}
	}
	t.Log("Team only: zero memory inputs, jobs, learning inputs and skill oracles")
}

// Run an ordinary personal turn on the same isolated daemon. Zero team
// captures are only meaningful if both collection pipelines really work.
func assertPersonalCapture(t *testing.T, ctx context.Context, cfg *config.Config, p config.Profile) {
	t.Helper()
	client, err := service.BridgeDialer(cfg)(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	id, err := client.NewSession(ctx, p.Workspace, nil)
	if err != nil {
		t.Fatal(err)
	}
	msg, err := client.Prompt(ctx, id, "Write the status word in lowercase.\nExpected output:\n```text\nok\n```", "personal-control")
	if err != nil {
		t.Fatal(err)
	}
	run := acp.RunID(msg)
	for {
		x, e := client.Execution(ctx, id, run)
		if e != nil || x.Status == "failed" || x.Status == "cancelled" || x.Status == "waiting_input" {
			t.Fatalf("personal run: %s %v", x.Status, e)
		}
		if x.Status == "completed" {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
	db := readOnlyDatabase(t, filepath.Join(p.DataDir, "harness.db"))
	// Automatic skill publication disables the optional oracle hook even for
	// personal sessions. The runtime hook itself is covered separately.
	for _, table := range []string{"memory_inputs", "memory_jobs", "harness_learning_inputs"} {
		var total, personal int
		if err := db.QueryRowContext(ctx, "SELECT count(*),count(CASE WHEN run_id=? THEN 1 END) FROM "+table, run).Scan(&total, &personal); err != nil || total != 1 || personal != 1 {
			t.Fatalf("%s: total=%d personal=%d err=%v", table, total, personal, err)
		}
	}
	var oracles int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM df_skill_task_oracles").Scan(&oracles); err != nil || oracles != 0 {
		t.Fatalf("automatic publication: oracles=%d err=%v", oracles, err)
	}
	t.Log("personal control: one memory input, queued job and learning input for the same run, automatic publication has no oracle hook")
}

func TestNativeTeamCheckpoint(t *testing.T) {
	for _, mode := range []string{"pair", "read"} {
		t.Run(mode, func(t *testing.T) {
			cfg, st := nativeFixture(t, "ok", "")
			p := cfg.Profiles["member"]
			raw, err := os.ReadFile(p.Config)
			if err != nil {
				t.Fatal(err)
			}
			if err = os.MkdirAll(filepath.Join(filepath.Dir(p.Config), "skills"), 0700); err != nil {
				t.Fatal(err)
			}
			config := strings.Replace(string(raw), "memory:\n  enabled: false", "memory:\n  enabled: true\n  single_user: true", 1)
			config = strings.Replace(config, "skills:\n  enabled: false", "skills:\n  enabled: true\n  path: ./skills", 1)
			if err = os.WriteFile(p.Config, []byte(config), 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Second)
			defer cancel()
			tm, err := st.CreateTeam(ctx, "checkpoint", "Checkpoints", "", []store.NewMember{{Name: "Author", Profile: p.Name}})
			if err != nil {
				t.Fatal(err)
			}
			members, err := st.Members(ctx, tm.ID)
			if err != nil {
				t.Fatal(err)
			}
			id := members[0].ID
			files := []string{"first.txt", "second.txt"}
			file := func(path string) string { return filepath.Join(p.Workspace, path) }
			if mode == "read" {
				files = []string{"checkpoint.txt"}
				for path, value := range map[string]string{"first.txt": "first-visible", "second.txt": "second-private"} {
					if err := os.WriteFile(file(path), []byte(value), 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
			input := store.RunInput{MemberIDs: []string{id}, Grants: []team.Grant{{MemberID: id, WriteFiles: files}}}
			job, _, err := st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: id, RequestKey: mode, Text: "checkpoint-" + mode, Access: "review", Input: input})
			if err != nil {
				t.Fatal(err)
			}
			var stop context.CancelFunc
			start := func() {
				c, quit := context.WithCancel(ctx)
				done := make(chan error, 1)
				srv := service.New(cfg, st, nil, nil)
				srv.Tick, srv.Poll = 40*time.Millisecond, 40*time.Millisecond
				go func() { done <- srv.Serve(c, ctx) }()
				stop = func() {
					quit()
					if e := <-done; e != nil && ctx.Err() == nil {
						t.Error(e)
					}
					stop = nil
				}
			}
			defer func() {
				if stop != nil {
					stop()
				}
			}()
			wait := func(v int64) team.Job {
				t.Helper()
				for {
					j, e := st.Job(ctx, job.ID)
					if e != nil || j.Status == team.StatusBlocked || j.Status == team.StatusFailed {
						t.Fatalf("checkpoint %v %s %s", e, j.Status, j.Error)
					}
					if team.Terminal(j.Status) || j.Status == team.StatusWaitingInput && j.ApprovalVersion > v && j.Decision == "" {
						return j
					}
					select {
					case <-ctx.Done():
						t.Fatalf("timeout %s %s", j.Status, j.Error)
					case <-time.After(50 * time.Millisecond):
					}
				}
			}
			allow := func(j team.Job) {
				t.Helper()
				if _, e := st.Decide(ctx, j.ID, "allow_once", j.ApprovalVersion); e != nil {
					t.Fatal(e)
				}
			}
			start()
			pending := wait(0)
			if mode == "read" {
				// Ask covers reads too. Approve the first read, then revoke the grant
				// while the write is pending and check the second read after restart.
				if pending.Status != team.StatusWaitingInput || !strings.Contains(pending.Permission, "read_file") {
					t.Fatal("missing read confirmation", pending.Status, pending.Permission)
				}
				allow(pending)
				pending = wait(pending.ApprovalVersion)
				if !strings.Contains(pending.Permission, "write_file") {
					t.Fatal("missing write checkpoint", pending.Status, pending.Permission)
				}
			}
			if mode == "pair" {
				allow(pending)
				pending = wait(pending.ApprovalVersion)
				if b, e := os.ReadFile(file("first.txt")); e != nil || string(b) != "one" {
					t.Fatal("first effect missing", e)
				}
				if _, e := os.Stat(file("second.txt")); !os.IsNotExist(e) {
					t.Fatal("second effect before grant")
				}
			}
			if pending.Status != team.StatusWaitingInput || pending.RunID == "" {
				t.Fatalf("expected approval, got %s", pending.Status)
			}
			stop()
			if mode == "read" {
				no := false
				if _, e := st.Restrict(ctx, job.ID, 1, team.Grant{MemberID: id, ReadWorkspace: &no}); e != nil {
					t.Fatal(e)
				}
			}
			if out, e := exec.CommandContext(ctx, p.Bridge, "--stop-daemon", "--config", p.Config, "--runtime-dir", p.RuntimeDir).CombinedOutput(); e != nil {
				t.Fatalf("stop: %v %.200s", e, out)
			}
			start()
			resumed := wait(pending.ApprovalVersion)
			if resumed.SessionID != pending.SessionID || resumed.RunID != pending.RunID {
				t.Fatal("replaced execution")
			}
			if mode == "pair" {
				if _, e := st.Decide(ctx, job.ID, "allow_once", pending.ApprovalVersion); e == nil {
					t.Fatal("stale grant accepted")
				}
				allow(resumed)
				resumed = wait(resumed.ApprovalVersion)
			}
			if resumed.Status != team.StatusCompleted {
				t.Fatalf("unexpected state %s", resumed.Status)
			}
			stop()
			assertNoPersonalCapture(t, p.DataDir)
			db := readOnlyDatabase(t, cfg.Database)
			check := func(query string, args ...any) int {
				t.Helper()
				var n int
				if e := db.QueryRowContext(ctx, query, args...).Scan(&n); e != nil {
					t.Fatal(e)
				}
				return n
			}
			if n := check("SELECT count(*) FROM workspace_leases") + check("SELECT count(*) FROM team_approvals WHERE state='waiting'"); n != 0 {
				t.Fatalf("outstanding %d", n)
			}
			if mode == "pair" {
				for path, value := range map[string]string{"first.txt": "one", "second.txt": "two"} {
					if b, e := os.ReadFile(file(path)); e != nil || string(b) != value {
						t.Fatalf("effect %s %v", path, e)
					}
				}
				n := check("SELECT count(*) FROM job_tool_calls WHERE job_id=? AND status='completed' AND receipt_state='completed'", job.ID)
				if n != 2 || check("SELECT count(*) FROM team_approvals WHERE state='sending:allow_once'") != 2 {
					t.Fatalf("completed receipts %d", n)
				}
				host := readOnlyDatabase(t, filepath.Join(p.DataDir, "harness.db"))
				if err := host.QueryRowContext(ctx, "SELECT count(*) FROM harness_tool_receipts WHERE run_id=? AND session_id=? AND state='completed'", pending.RunID, pending.SessionID).Scan(&n); err != nil || n != 2 {
					t.Fatalf("host receipts %d %v", n, err)
				}
				t.Log("one execution, two approvals, two host receipts, no waiting approval or lease")
				assertPersonalCapture(t, ctx, cfg, p)
			} else {
				if _, e := os.Stat(file("checkpoint.txt")); !os.IsNotExist(e) {
					t.Fatal("revoked write executed")
				}
				if check("SELECT count(*) FROM team_approvals WHERE operation='read_file' AND state='sending:allow_once' AND revision=1") != 1 || check("SELECT count(*) FROM team_approvals WHERE operation='read_file' AND state='sending:reject' AND revision>1") != 1 {
					t.Fatal("read policy revisions mismatch")
				}
				t.Log("read once with approval, second read rejected after policy update and restart")
			}
		})
	}
}
