package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/config"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/store"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

func TestManageTeamsBeforeConfiguringProfiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "team.toml")
	write := func(profiles string) {
		t.Helper()
		if err := os.WriteFile(path, []byte("database = \"team.sqlite3\"\n"+profiles), 0600); err != nil {
			t.Fatal(err)
		}
	}
	invoke := func(ok bool, args ...string) string {
		t.Helper()
		var out bytes.Buffer
		if err := run(append([]string{"--config", path}, args...), &out); (err == nil) != ok {
			t.Fatalf("%v: %v, output: %s", args, err, &out)
		}
		return strings.TrimSpace(out.String())
	}
	write("")
	if result := invoke(true, "profiles", "--json"); result != "[]" {
		t.Fatalf("profiles: %s", result)
	}
	var tm team.Team
	if err := json.Unmarshal([]byte(invoke(true, "team", "create", "--name", "Docs", "--json")), &tm); err != nil || tm.ID == "" {
		t.Fatalf("create team: %v, %v", tm, err)
	}
	invoke(true, "team", "list", "--json")
	invoke(true, "team", "update", tm.ID, "--name", "Team", "--goal", "publish", "--json")
	invoke(true, "team", "update", tm.ID, "--goal", "", "--json")
	invoke(true, "team", "show", tm.ID, "--json")
	invoke(true, "task", "threads", "--with-status")
	invoke(false, "member", "add", tm.ID, "worker=local")
	invoke(false, "serve")
	write("[profiles.local]\nbridge='bridge'\nruntime_dir='runtime'\nworkspace='workspace'\n")
	invoke(true, "member", "add", tm.ID, "worker=local")
	write("")
	invoke(false, "send", tm.ID, "worker", "task")
	invoke(false, "task", "submit", tm.ID, "@worker task", "--request-id", "no-profile")
	if result := invoke(true, "task", "threads"); result != "[]" {
		t.Fatalf("queued work without a node: %s", result)
	}
}

func TestDesktopAssignmentSnapshotCursorAndArtifactAcceptance(t *testing.T) {
	c, out, tm, members := testCLI(t)
	ctx := context.Background()
	ws := t.TempDir()
	c.cfg = &config.Config{Profiles: map[string]config.Profile{"p": {Workspace: ws}}}
	if err := c.taskCommand(ctx, []string{"submit", tm.ID, "@B 请复核", "--edit", "report.md", "--request-id", "once"}); err != nil {
		t.Fatal(err)
	}
	var submitted struct {
		SchemaVersion int
		Created       bool
		Job           team.Job
	}
	if err := json.Unmarshal(out.Bytes(), &submitted); err != nil || submitted.SchemaVersion != 1 || !submitted.Created || submitted.Job.MemberID != members[1].ID || submitted.Job.Text != "请复核" {
		t.Fatalf("submit: %s %v", out, err)
	}
	j := submitted.Job
	out.Reset()
	if err := c.taskCommand(ctx, []string{"show", j.ID}); err != nil {
		t.Fatal(err)
	}
	var view struct{ Task team.Task }
	if err := json.Unmarshal(out.Bytes(), &view); err != nil || view.Task.Policy.Access != "edit" || view.Task.Policy.Acceptance != "unverified" || len(view.Task.Steps) != 1 {
		t.Fatal(out.String())
	}
	if _, err := c.st.Finish(ctx, j.ID, team.StatusCompleted, "done", ""); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := c.taskCommand(ctx, []string{"events", j.ID, "--after", fmt.Sprint(view.Task.Cursor)}); err != nil {
		t.Fatal(err)
	}
	var feed struct {
		Cursor int64
		Events []team.Event
	}
	if err := json.Unmarshal(out.Bytes(), &feed); err != nil || len(feed.Events) != 1 || feed.Cursor <= view.Task.Cursor {
		t.Fatal(out.String())
	}
	if err := os.WriteFile(filepath.Join(ws, "report.md"), []byte("checked"), 0600); err != nil {
		t.Fatal(err)
	}
	accept := []string{"accept", j.ID, "--evidence", "verified contents", "--revision", "1", "--sha256"}
	if err := c.taskCommand(ctx, append(accept, "wrong")); err == nil {
		t.Fatal("accepted different artifact version")
	}
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte("checked")))
	out.Reset()
	if err := c.taskCommand(ctx, append(accept, hash)); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(out.Bytes(), &view); err != nil || view.Task.Policy.ArtifactSHA256 != hash || view.Task.Policy.Acceptance != "accepted" {
		t.Fatal(out.String())
	}
	if err := c.send(ctx, []string{tm.ID, "@B　独立检查"}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := c.taskCommand(ctx, []string{"submit", tm.ID, "请复核 user@example.org", "--member-id", members[1].ID, "--request-id", "by-id", "--materials", "release.md", "--material-version", "v1", "--criteria", "compare checksums"}); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(out.Bytes(), &submitted); err != nil {
		t.Fatal(err)
	}
	if task, err := c.st.Task(ctx, submitted.Job.ID); err != nil || task.Policy.Brief == nil || task.Policy.Brief.Version != "v1" || submitted.Job.Text != "请复核 user@example.org" {
		t.Fatal("roster ID or review materials lost")
	}
	if err := c.taskCommand(ctx, []string{"submit", tm.ID, "@Bad 请复核", "--request-id", "bad"}); err == nil {
		t.Fatal("unknown member was dispatched")
	}
	if err := c.taskCommand(ctx, []string{"submit", tm.ID, "@B 请复核", "--request-id", "bad", "--edit", "../outside"}); err == nil {
		t.Fatal("non-local edit grant")
	}
}

func testCLI(t *testing.T) (*cli, *bytes.Buffer, team.Team, []team.Member) {
	t.Helper()
	pollEvery = time.Millisecond
	st, err := store.Open(filepath.Join(t.TempDir(), "team.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	tm, err := st.CreateTeam(context.Background(), "k", "T", "goal", []store.NewMember{{Name: "A", Profile: "p"}, {Name: "B", Profile: "p"}})
	if err != nil {
		t.Fatal(err)
	}
	members, _ := st.Members(context.Background(), tm.ID)
	out := &bytes.Buffer{}
	cfg := &config.Config{Profiles: map[string]config.Profile{"p": {Name: "p"}}}
	return &cli{cfg: cfg, st: st, out: out}, out, tm, members
}

func start(t *testing.T, st *store.Store, id string) {
	t.Helper()
	ctx := context.Background()
	if _, err := st.Freeze(ctx, id, "s", "input"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Admitted(ctx, id, id+"/user", id); err != nil {
		t.Fatal(err)
	}
}

// send --wait returns the root member's answer after its handoff returns,
// not the first turn that only delegated the work.
func TestWaitFollowsTheHandoffToTheFinalAnswer(t *testing.T) {
	c, out, tm, m := testCLI(t)
	ctx := context.Background()
	root, _, _ := c.st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "capital?", RequestKey: "u", Access: "review"})
	done := make(chan error, 1)
	go func() { done <- c.waitTask(ctx, root.ID, 0) }()
	start(t, c.st, root.ID)
	peer, _, _ := c.st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: "B", SourceMemberID: m[0].ID, SourceScope: root.ID, Text: "confirm", RequestKey: "p"})
	if _, err := c.st.Finish(ctx, root.ID, team.StatusCompleted, "Asked B.", ""); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		t.Fatalf("wait returned while B was still working: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	if _, err := c.st.Finish(ctx, peer.ID, team.StatusCompleted, "Paris.", ""); err != nil {
		t.Fatal(err)
	}
	task, _ := c.st.Task(ctx, root.ID)
	jobs, _ := c.st.Jobs(ctx, tm.ID)
	receipt := jobs[len(jobs)-1]
	if task.Status != team.StatusRunning || receipt.Kind != team.KindReceipt {
		t.Fatalf("task %s, last job %s", task.Status, receipt.Kind)
	}
	if _, err := c.st.Finish(ctx, receipt.ID, team.StatusCompleted, "Paris, confirmed by B.", ""); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(out.String()); got != "Paris, confirmed by B." {
		t.Fatalf("printed %q", got)
	}
}

// A task waiting for an approval ends the wait with its own exit code, so a
// script can ask the user instead of hanging.
func TestWaitDeliversTimeoutAnswerBeforeReconciliation(t *testing.T) {
	c, out, tm, members := testCLI(t)
	ctx := context.Background()
	now := time.Now()
	c.st.SetClock(func() time.Time { return now })
	edit := store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "prepare report", RequestKey: "edit", Access: "edit", Target: "report.md", WriteKey: "canonical/report.md"}
	root, _, err := c.st.Enqueue(ctx, edit)
	if err != nil {
		t.Fatal(err)
	}
	start(t, c.st, root.ID)
	child, _, err := c.st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: "B", SourceMemberID: members[0].ID, SourceScope: root.ID, Text: "verify", RequestKey: "peer", TimeoutMinutes: 1})
	if err != nil {
		t.Fatal(err)
	}
	start(t, c.st, child.ID)
	if _, err := c.st.Finish(ctx, root.ID, team.StatusCompleted, "delegated", ""); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	if n, err := c.st.ExpireHandoffs(ctx, 0); err != nil || n != 1 {
		t.Fatalf("expired %d: %v", n, err)
	}
	if task, err := c.st.Task(ctx, root.ID); err != nil || task.Answer != nil {
		t.Fatalf("exposed the delegation before its timeout receipt was processed: %+v %v", task, err)
	}
	receipt := team.Identity(child.ID, "timeout")
	if _, err := c.st.Finish(ctx, receipt, team.StatusCompleted, "available findings", ""); err != nil {
		t.Fatal(err)
	}
	if err := c.waitTask(ctx, root.ID, time.Second); err != nil || strings.TrimSpace(out.String()) != "available findings" {
		t.Fatalf("wait returned %q, %v", out, err)
	}
	task, err := c.st.Task(ctx, root.ID)
	if err != nil || task.Status != team.StatusCompleted || task.Unfinished != 1 {
		t.Fatalf("task = %+v %v", task, err)
	}
	digest := strings.Repeat("a", 64)
	if err := c.st.Accept(ctx, root.ID, task.Policy.Revision, "verified", digest); !errors.Is(err, team.ErrInvalid) {
		t.Fatalf("accepted before cancellation reconciliation: %v", err)
	}
	edit.RequestKey = "second"
	if _, _, err := c.st.Enqueue(ctx, edit); !errors.Is(err, team.ErrInvalid) {
		t.Fatalf("lost the write lease: %v", err)
	}
	if _, err := c.st.Finish(ctx, child.ID, team.StatusCancelled, "", "cancelled by daemon"); err != nil {
		t.Fatal(err)
	}
	if err := c.st.Accept(ctx, root.ID, task.Policy.Revision, "verified", digest); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.st.Enqueue(ctx, edit); err != nil {
		t.Fatal(err)
	}
}

func TestWaitStopsForAnApproval(t *testing.T) {
	c, _, tm, _ := testCLI(t)
	ctx := context.Background()
	j, _, err := c.st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "write it", RequestKey: "u", Access: "edit", Target: "report.md", WriteKey: "canonical/report.md"})
	if err != nil {
		t.Fatal(err)
	}
	start(t, c.st, j.ID)
	snapshot, _ := c.st.Task(ctx, j.ID)
	if _, err := c.st.WaitForInput(ctx, j.ID, `{"title":"write_file"}`, snapshot.Policy.Revision); err != nil {
		t.Fatal(err)
	}
	var exit exitError
	if err := c.waitTask(ctx, j.ID, time.Minute); !errors.As(err, &exit) || exit.code != exitApproval {
		t.Fatalf("wait = %v", err)
	}
}

func TestSendWaitAfterRetentionReturnsTheChainOutcome(t *testing.T) {
	for _, tc := range []struct {
		status string
		code   int
	}{
		{team.StatusCompleted, 0}, {team.StatusFailed, exitFailed}, {team.StatusCancelled, exitCancelled},
	} {
		t.Run(tc.status, func(t *testing.T) {
			c, out, tm, members := testCLI(t)
			ctx := context.Background()
			c.st.SetClock(func() time.Time { return time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC) })
			root, _, err := c.st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "check", RequestKey: "old", Access: "review"})
			if err != nil {
				t.Fatal(err)
			}
			start(t, c.st, root.ID)
			peer, _, err := c.st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: "B", SourceMemberID: members[0].ID, SourceScope: root.ID, Text: "verify", RequestKey: "peer"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err = c.st.Finish(ctx, root.ID, team.StatusCompleted, "Asked B.", ""); err != nil {
				t.Fatal(err)
			}
			if _, err = c.st.Finish(ctx, peer.ID, team.StatusCompleted, "checked", ""); err != nil {
				t.Fatal(err)
			}
			if _, err = c.st.Finish(ctx, team.Identity(peer.ID, "receipt"), tc.status, "old answer", ""); err != nil {
				t.Fatal(err)
			}
			if n, err := c.st.Purge(ctx, time.Now().Add(-24*time.Hour)); n != 1 || err != nil {
				t.Fatalf("purged %d: %v", n, err)
			}
			check := func(err error) {
				t.Helper()
				if tc.code == 0 {
					if err != nil {
						t.Fatal(err)
					}
					return
				}
				var exit exitError
				if !errors.As(err, &exit) || exit.code != tc.code || !strings.Contains(exit.msg, "history expired") {
					t.Fatalf("wait = %v, want code %d", err, tc.code)
				}
			}
			check(c.send(ctx, []string{tm.Name, "A", "check", "--request-id", "old", "--wait"}))
			check(c.wait(ctx, []string{root.ID[:8]}))
			if jobs, err := c.st.Jobs(ctx, tm.ID); err != nil || len(jobs) != 0 || out.Len() != 0 {
				t.Fatalf("replayed expired job or printed unavailable answer: jobs=%d stdout=%q err=%v", len(jobs), out, err)
			}
		})
	}
}

func TestWaitAfterUpgradingLegacyTombstones(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.sqlite3")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE tombstones(id TEXT PRIMARY KEY,team_id TEXT,member_id TEXT,root TEXT,fingerprint TEXT,status TEXT,purged_at TEXT);
		INSERT INTO tombstones VALUES('1234567890','team','member','1234567890','key','completed','2020-01-01')`)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	c := &cli{st: st, out: &bytes.Buffer{}}
	var exit exitError
	if err = c.wait(context.Background(), []string{"123456"}); !errors.As(err, &exit) || exit.code != exitHistoryExpired || !strings.Contains(exit.msg, "final task status unavailable") {
		t.Fatalf("legacy wait = %v", err)
	}
}

// send submits a read-only task unless --edit grants one file, and cancel
// stops the whole task the named job belongs to.
func TestSendSubmitsTasksAndCancelStopsTheChain(t *testing.T) {
	c, out, tm, members := testCLI(t)
	ctx := context.Background()
	ws := t.TempDir()
	c.cfg = &config.Config{Profiles: map[string]config.Profile{"p": {Workspace: ws}}}
	if err := c.send(ctx, []string{tm.Name, "A", "review", "this", "--request-id", "r"}); err != nil {
		t.Fatal(err)
	}
	if err := c.send(ctx, []string{tm.Name, "@B", "fix it", "--request-id", "e", "--edit", "notes.md"}); err != nil {
		t.Fatal(err)
	}
	review, _ := c.st.Task(ctx, team.Identity(tm.ID, "user", "r"))
	edit, _ := c.st.Task(ctx, team.Identity(tm.ID, "user", "e"))
	if review.Policy.Access != "review" || review.MemberID != members[0].ID || edit.Policy.Access != "edit" || edit.Policy.Target != "notes.md" || edit.MemberID != members[1].ID {
		t.Fatalf("review %+v, edit %+v", review.Policy, edit.Policy)
	}
	start(t, c.st, review.Root)
	peer, _, err := c.st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: "B", SourceMemberID: members[0].ID, SourceScope: review.Root, Text: "help", RequestKey: "p"})
	if err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err = c.cancel(ctx, []string{peer.ID[:8]}); err != nil {
		t.Fatal(err)
	}
	if j, _ := c.st.Job(ctx, peer.ID); j.Status != team.StatusCancelled {
		t.Fatalf("queued handoff %s", j.Status)
	}
	if j, _ := c.st.Job(ctx, review.Root); j.Status != team.StatusCancelling {
		t.Fatalf("running root %s", j.Status)
	}
	for _, removed := range []string{"approve", "retry"} {
		if err = run([]string{"--config", "/nonexistent.toml", removed, "x"}, out); err == nil || !strings.Contains(err.Error(), "was removed") {
			t.Fatalf("%s still runs", removed)
		}
	}
}
