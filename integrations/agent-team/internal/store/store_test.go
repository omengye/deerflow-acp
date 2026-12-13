package store_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/store"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

func open(t *testing.T) (*store.Store, team.Team, []team.Member) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "team.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	tm, err := st.CreateTeam(context.Background(), "k", "T", "goal", []store.NewMember{{Name: "A", Profile: "p"}, {Name: "B", Profile: "p"}, {Name: "C", Profile: "p"}})
	if err != nil {
		t.Fatal(err)
	}
	members, _ := st.Members(context.Background(), tm.ID)
	return st, tm, members
}

// fill completes a request the way its sender would: a user request starts
// a review task unless it names its access, and a peer request comes from
// the task conversation its sender is executing.
func fill(t *testing.T, st *store.Store, r store.EnqueueRequest) store.EnqueueRequest {
	t.Helper()
	if r.SourceMemberID == "" && r.Access == "" {
		r.Access = "review"
	}
	if r.SourceMemberID != "" && r.SourceScope == "" {
		jobs, err := st.Jobs(context.Background(), r.TeamID)
		if err != nil {
			t.Fatal(err)
		}
		for _, j := range jobs {
			if j.MemberID == r.SourceMemberID && (j.Status == team.StatusSubmitting || j.Status == team.StatusRunning) {
				r.SourceScope = j.ScopeID
				break
			}
		}
	}
	return r
}

func enqueue(t *testing.T, st *store.Store, r store.EnqueueRequest) team.Job {
	t.Helper()
	j, _, err := st.Enqueue(context.Background(), fill(t, st, r))
	if err != nil {
		t.Fatal(err)
	}
	return j
}

// run moves a job to running, as the service does after admission.
func run(t *testing.T, st *store.Store, id string) {
	t.Helper()
	ctx := context.Background()
	if _, err := st.Freeze(ctx, id, "s", "input"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Admitted(ctx, id, "r/user", "r"); err != nil {
		t.Fatal(err)
	}
}

func TestCreateTeamRetriesUseOriginalIntent(t *testing.T) {
	ctx := t.Context()
	st, tm, members := open(t)
	if _, err := st.RemoveMember(ctx, tm.ID, members[0].ID); err != nil {
		t.Fatal(err)
	}
	name, goal := "Renamed", "New goal"
	if _, err := st.UpdateTeam(ctx, tm.ID, &name, &goal); err != nil {
		t.Fatal(err)
	}
	initial := []store.NewMember{{Name: "A", Profile: "p"}, {Name: "B", Profile: "p"}, {Name: "C", Profile: "p"}}
	if got, err := st.CreateTeam(ctx, "k", " T ", "goal", initial); err != nil || got.ID != tm.ID || got.Name != name || got.Goal != goal {
		t.Fatalf("retry must return the current team without overwriting it: %+v, %v", got, err)
	}
	for _, changed := range [][]store.NewMember{initial[1:], {initial[1], initial[0], initial[2]}} {
		if _, err := st.CreateTeam(ctx, "k", "T", "goal", changed); !errors.Is(err, team.ErrInvalid) {
			t.Fatalf("accepted changed creation parameters: %v", err)
		}
	}
	if got, err := st.Members(ctx, tm.ID); err != nil || len(got) != 2 {
		t.Fatalf("replay changed roster: %v, %v", got, err)
	}
}

func TestLegacyTeamReplayRequiresMatchBeforePinning(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "legacy.sqlite3")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	id := team.Identity("team", "legacy")
	if _, err = db.Exec("CREATE TABLE teams(id TEXT PRIMARY KEY, name TEXT NOT NULL, goal TEXT NOT NULL, created_at TEXT NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("INSERT INTO teams VALUES(?,?,?,?)", id, "Old", "Goal", "2026-01-01T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err = st.CreateTeam(ctx, "legacy", "Different", "Goal", nil); !errors.Is(err, team.ErrInvalid) {
		t.Fatalf("accepted mismatched legacy replay: %v", err)
	}
	if _, err = st.CreateTeam(ctx, "legacy", "Old", "Goal", nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.AddMember(ctx, id, store.NewMember{Name: "new", Profile: "desktop"}); err != nil {
		t.Fatal(err)
	}
	if got, err := st.CreateTeam(ctx, "legacy", "Old", "Goal", nil); err != nil || got.ID != id {
		t.Fatalf("verified legacy replay: %v, %v", got, err)
	}
}

func TestDatabasePathPreservesReservedURICharacters(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data #100%")
	ctx := context.Background()
	for _, name := range []string{"team#one.sqlite3", "team#two.sqlite3"} {
		path := filepath.Join(dir, name)
		st, err := store.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		if teams, err := st.Teams(ctx); err != nil || len(teams) != 0 {
			t.Fatalf("%s opened another database: teams=%v err=%v", name, teams, err)
		}
		_, err = st.CreateTeam(ctx, "k", name, "goal", []store.NewMember{{Name: "A", Profile: "p"}, {Name: "B", Profile: "p"}})
		st.Close()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
}

// Retrying a request with its key returns the original job; reusing the key
// for different work is rejected.
func TestEnqueueIsIdempotentPerSourceAndKey(t *testing.T) {
	st, tm, _ := open(t)
	first := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "task", RequestKey: "r1"})
	again, created, err := st.Enqueue(context.Background(), fill(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "a", Text: "task", RequestKey: "r1"}))
	if err != nil || created || again.ID != first.ID {
		t.Fatalf("retry = %v %v %v", again.ID, created, err)
	}
	if _, _, err = st.Enqueue(context.Background(), fill(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "other", RequestKey: "r1"})); !errors.Is(err, team.ErrInvalid) {
		t.Fatalf("key reuse = %v", err)
	}
}

// Every request is a task conversation: the user names the task's access,
// and a member delegates only from the task conversation it is executing.
func TestEveryRequestIsAnIsolatedTask(t *testing.T) {
	st, tm, m := open(t)
	ctx := context.Background()
	if _, _, err := st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "no access", RequestKey: "u0"}); !errors.Is(err, team.ErrInvalid) {
		t.Fatalf("user request without access = %v", err)
	}
	root := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "start", RequestKey: "u"})
	if root.ScopeID != root.ID || root.Profile != "p" {
		t.Fatalf("root scope %q profile %q", root.ScopeID, root.Profile)
	}
	if _, _, err := st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: "B", SourceMemberID: m[0].ID, Text: "idle", RequestKey: "p0"}); !errors.Is(err, team.ErrInvalid) {
		t.Fatalf("peer request without a task conversation = %v", err)
	}
	run(t, st, root.ID)
	if _, _, err := st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: "B", SourceMemberID: m[0].ID, SourceScope: "another", Text: "foreign", RequestKey: "p1"}); !errors.Is(err, team.ErrInvalid) {
		t.Fatalf("peer request from a foreign conversation = %v", err)
	}
	peer := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "B", SourceMemberID: m[0].ID, Text: "check", RequestKey: "p2"})
	if peer.ScopeID != peer.ID || peer.Root != root.ID || peer.ParentID != root.ID {
		t.Fatalf("peer request %+v", peer)
	}
	if _, err := st.Finish(ctx, peer.ID, team.StatusCompleted, "checked", ""); err != nil {
		t.Fatal(err)
	}
	receipt, err := st.Job(ctx, team.Identity(peer.ID, "receipt"))
	if err != nil || receipt.ScopeID != root.ID || receipt.MemberID != m[0].ID {
		t.Fatalf("receipt %+v %v", receipt, err)
	}
}

// A member running two tasks at once delegates from each of them: the
// conversation a team tool belongs to, not the member, names the parent.
func TestConcurrentTasksOfAMemberDelegateSeparately(t *testing.T) {
	st, tm, m := open(t)
	ctx := context.Background()
	first := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "first", RequestKey: "u1"})
	second := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "second", RequestKey: "u2"})
	run(t, st, first.ID)
	run(t, st, second.ID)
	for _, task := range []team.Job{first, second} {
		if head, active, err := st.Executing(ctx, tm.ID, m[0].ID, task.ScopeID); err != nil || !active || head.ID != task.ID {
			t.Fatalf("executing in %s: %+v %v %v", task.ID, head, active, err)
		}
	}
	peer := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "B", SourceMemberID: m[0].ID, SourceScope: second.ScopeID, Text: "check", RequestKey: "p"})
	if peer.Root != second.ID || peer.ParentID != second.ID {
		t.Fatalf("peer request attributed to %s", peer.ParentID)
	}
	if busy, err := st.ScopeBusy(ctx, tm.ID, m[0].ID, first.ScopeID); err != nil || !busy {
		t.Fatalf("busy %v %v", busy, err)
	}
	if _, err := st.Finish(ctx, first.ID, team.StatusCompleted, "done", ""); err != nil {
		t.Fatal(err)
	}
	if busy, err := st.ScopeBusy(ctx, tm.ID, m[0].ID, first.ScopeID); err != nil || busy {
		t.Fatalf("busy after finishing %v %v", busy, err)
	}
}

// A peer request sent while its sender executes a job continues that job's
// chain, and a chain stops at 12 requests so agents cannot loop forever.
func TestPeerRequestsShareABoundedChain(t *testing.T) {
	st, tm, m := open(t)
	parent := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "start", RequestKey: "u"})
	run(t, st, parent.ID)
	child := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "B", SourceMemberID: m[0].ID, Text: "help", RequestKey: "p0"})
	if child.Root != parent.Root || child.ParentID != parent.ID {
		t.Fatalf("child = root %s parent %s", child.Root, child.ParentID)
	}
	for i := 1; i < team.MaxChainRequests-1; i++ {
		enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "C", SourceMemberID: m[0].ID, Text: "more", RequestKey: fmt.Sprint("p", i)})
	}
	_, _, err := st.Enqueue(context.Background(), fill(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "C", SourceMemberID: m[0].ID, Text: "one too many", RequestKey: "over"}))
	if !errors.Is(err, team.ErrInvalid) || !strings.Contains(err.Error(), "chain") {
		t.Fatalf("13th chain request = %v", err)
	}
	// A request the user sends starts a new chain.
	enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "C", Text: "fresh", RequestKey: "u2"})
}

// Finishing a peer request queues its receipt to the requester in the same
// transaction; user requests and cancelled requests have none.
func TestFinishReturnsPeerResultsAsReceipts(t *testing.T) {
	st, tm, m := open(t)
	ctx := context.Background()
	parent := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "start", RequestKey: "u"})
	run(t, st, parent.ID)
	peer := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "B", SourceMemberID: m[0].ID, Text: "check", RequestKey: "p"})
	cancelled := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "C", SourceMemberID: m[0].ID, Text: "drop", RequestKey: "q"})
	if _, err := st.Finish(ctx, peer.ID, team.StatusCompleted, "checked", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Cancel(ctx, cancelled.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Finish(ctx, parent.ID, team.StatusCompleted, "done", ""); err != nil {
		t.Fatal(err)
	}
	jobs, _ := st.Jobs(ctx, tm.ID)
	var receipts []team.Job
	for _, j := range jobs {
		if j.Kind == team.KindReceipt {
			receipts = append(receipts, j)
		}
	}
	if len(receipts) != 1 || receipts[0].MemberID != m[0].ID || receipts[0].SourceMemberID != m[1].ID || receipts[0].ParentID != peer.ID || !strings.Contains(receipts[0].Text, "checked") {
		t.Fatalf("receipts = %+v", receipts)
	}
	// A repeated finish does not duplicate the receipt.
	if _, err := st.Finish(ctx, peer.ID, team.StatusCompleted, "checked", ""); err != nil {
		t.Fatal(err)
	}
	if again, _ := st.Jobs(ctx, tm.ID); len(again) != len(jobs) {
		t.Fatalf("finish replay added jobs: %d → %d", len(jobs), len(again))
	}
}

// B delegates twice. While handling the first receipt it requests one more
// check. Cancelling its last pending sibling must release exactly one final
// receipt to A, with the job ID of B's full reviewed answer.
func TestHandoffWaitsForSiblingAndWorkDelegatedFromAReceipt(t *testing.T) {
	st, tm, m := open(t)
	ctx := context.Background()
	send := func(target, sender, key string) team.Job {
		t.Helper()
		return enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: target, SourceMemberID: sender, Text: key, RequestKey: key})
	}
	finish := func(id, text string) {
		t.Helper()
		if _, err := st.Finish(ctx, id, team.StatusCompleted, text, ""); err != nil {
			t.Fatal(err)
		}
	}
	root := send("A", "", "start")
	run(t, st, root.ID)
	peer := send("B", m[0].ID, "review")
	finish(root.ID, "Asked B.")
	run(t, st, peer.ID)
	first := send("C", m[1].ID, "first")
	sibling := send("A", m[1].ID, "optional")
	finish(peer.ID, "Asked for checks.")
	finish(first.ID, "first evidence")
	firstReceipt := team.Identity(first.ID, "receipt")
	run(t, st, firstReceipt)
	next := send("C", m[1].ID, "follow-up")
	if next.ParentID != firstReceipt {
		t.Fatalf("follow-up parent %q", next.ParentID)
	}
	finish(firstReceipt, "Asked for more evidence.")
	finish(next.ID, "remaining evidence")
	lastReceipt := team.Identity(next.ID, "receipt")
	full := strings.Repeat("reviewed ", 1500)
	finish(lastReceipt, full)

	finalID := team.Identity(lastReceipt, "receipt")
	if _, err := st.Job(ctx, finalID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("receipt issued before sibling settled: %v", err)
	}
	if _, err := st.Cancel(ctx, sibling.ID); err != nil {
		t.Fatal(err)
	}
	final, err := st.Job(ctx, finalID)
	if err != nil || final.ParentID != peer.ID || final.MemberID != m[0].ID {
		t.Fatalf("final receipt=%+v, err=%v", final, err)
	}
	var payload struct {
		Request   string `json:"request_id"`
		ResultJob string `json:"result_job_id"`
		Bytes     int    `json:"result_bytes"`
	}
	if err = json.Unmarshal([]byte(final.Text), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Request != peer.ID || payload.ResultJob != lastReceipt || payload.Bytes != len(full) {
		t.Fatalf("wrong result reference: %+v", payload)
	}
	if text, err := st.Output(ctx, payload.ResultJob); err != nil || text != full {
		t.Fatalf("full result bytes=%d err=%v", len(text), err)
	}
	finish(finalID, "A's final answer")
	task, err := st.Task(ctx, root.ID)
	if err != nil || task.Jobs != 8 || task.Unfinished != 0 || task.Answer == nil || task.Answer.ID != finalID {
		t.Fatalf("final task=%+v err=%v", task, err)
	}
}

// Cancelling a queued job ends it; a submitted one waits for its run to stop.
func TestCancelDependsOnSubmission(t *testing.T) {
	st, tm, _ := open(t)
	ctx := context.Background()
	queued := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "a", RequestKey: "1"})
	running := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "B", Text: "b", RequestKey: "2"})
	run(t, st, running.ID)
	if j, _ := st.Cancel(ctx, queued.ID); j.Status != team.StatusCancelled {
		t.Fatalf("queued → %s", j.Status)
	}
	if j, _ := st.Cancel(ctx, running.ID); j.Status != team.StatusCancelling {
		t.Fatalf("running → %s", j.Status)
	}
}

// A member can leave only when no work is addressed to it; once gone it can
// neither receive nor send requests.
func TestRemovedMemberTakesNoWork(t *testing.T) {
	st, tm, m := open(t)
	ctx := context.Background()
	j := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "C", Text: "task", RequestKey: "1"})
	if _, err := st.RemoveMember(ctx, tm.ID, "C"); !errors.Is(err, team.ErrInvalid) {
		t.Fatalf("removing a busy member = %v", err)
	}
	if _, err := st.Cancel(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RemoveMember(ctx, tm.ID, "c"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RemoveMember(ctx, tm.ID, "B"); err != nil {
		t.Fatalf("removing an idle member = %v", err)
	}
	if _, _, err := st.Enqueue(ctx, fill(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "C", Text: "more", RequestKey: "2"})); !errors.Is(err, team.ErrInvalid) {
		t.Fatalf("request to a removed member = %v", err)
	}
	if _, _, err := st.Enqueue(ctx, fill(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "A", SourceMemberID: m[2].ID, Text: "from C", RequestKey: "3"})); !errors.Is(err, team.ErrInvalid) {
		t.Fatalf("request from a removed member = %v", err)
	}
}

// A returning member keeps its ID, so its history stays attributed.
func TestReturningMemberKeepsItsID(t *testing.T) {
	st, tm, m := open(t)
	ctx := context.Background()
	if _, err := st.RemoveMember(ctx, tm.ID, "C"); err != nil {
		t.Fatal(err)
	}
	back, created, err := st.AddMember(ctx, tm.ID, store.NewMember{Name: "C", Profile: "q", Description: "returns"})
	if err != nil || !created {
		t.Fatalf("add back = %v %v", created, err)
	}
	if back.ID != m[2].ID {
		t.Fatalf("returning member = %+v", back)
	}
	members, _ := st.Members(ctx, tm.ID)
	if got := members[len(members)-1]; got.Name != "C" || got.Profile != "q" {
		t.Fatalf("roster entry = %+v", got)
	}
	// Repeating the addition changes nothing; a different one is rejected.
	if _, created, err = st.AddMember(ctx, tm.ID, store.NewMember{Name: "c", Profile: "q", Description: "returns"}); err != nil || created {
		t.Fatalf("repeat = %v %v", created, err)
	}
	if _, _, err = st.AddMember(ctx, tm.ID, store.NewMember{Name: "C", Profile: "p"}); !errors.Is(err, team.ErrInvalid) {
		t.Fatalf("conflicting addition = %v", err)
	}
}

// A team stops growing at its member limit.
func TestAddMemberStopsAtTheLimit(t *testing.T) {
	st, tm, _ := open(t)
	ctx := context.Background()
	for i := 3; i < team.MaxMembers; i++ {
		if _, _, err := st.AddMember(ctx, tm.ID, store.NewMember{Name: fmt.Sprint("M", i), Profile: "p"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := st.AddMember(ctx, tm.ID, store.NewMember{Name: "Extra", Profile: "p"}); !errors.Is(err, team.ErrInvalid) {
		t.Fatalf("ninth member = %v", err)
	}
}

// The result of a request sent by a member who has since left is kept but
// not returned as a receipt, which would have no one to run it.
func TestNoReceiptForARemovedRequester(t *testing.T) {
	st, tm, m := open(t)
	ctx := context.Background()
	root := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "C", Text: "start", RequestKey: "u"})
	run(t, st, root.ID)
	peer := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "B", SourceMemberID: m[2].ID, Text: "check", RequestKey: "p"})
	if _, err := st.Finish(ctx, root.ID, team.StatusCompleted, "Asked B.", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RemoveMember(ctx, tm.ID, "C"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Finish(ctx, peer.ID, team.StatusCompleted, "checked", ""); err != nil {
		t.Fatal(err)
	}
	jobs, _ := st.Jobs(ctx, tm.ID)
	for _, j := range jobs {
		if j.Kind == team.KindReceipt {
			t.Fatalf("receipt queued for a removed member: %+v", j)
		}
	}
	if j, _ := st.Job(ctx, peer.ID); j.Status != team.StatusCompleted || *j.Result != "checked" {
		t.Fatalf("peer job = %s", j.Status)
	}
	events, _ := st.Events(ctx, "", root.ID, 0, 100)
	skipped := 0
	for _, e := range events {
		if e.Kind == "receipt" && e.Status == "skipped" && e.JobID == peer.ID {
			skipped++
		}
	}
	if skipped != 1 {
		t.Fatalf("skipped receipt recorded %d times", skipped)
	}
}

// A description can change while the member works; moving it to another
// profile, which is another daemon, waits until it is idle.
func TestProfileChangeNeedsAnIdleMember(t *testing.T) {
	st, tm, _ := open(t)
	ctx := context.Background()
	j := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "task", RequestKey: "1"})
	desc, profile := "lead reviewer", "q"
	if got, err := st.UpdateMember(ctx, tm.ID, "A", nil, &desc); err != nil || got.Description != desc {
		t.Fatalf("description update = %+v %v", got, err)
	}
	if _, err := st.UpdateMember(ctx, tm.ID, "A", &profile, nil); !errors.Is(err, team.ErrInvalid) {
		t.Fatalf("profile change while busy = %v", err)
	}
	if _, err := st.Finish(ctx, j.ID, team.StatusCompleted, "done", ""); err != nil {
		t.Fatal(err)
	}
	if got, err := st.UpdateMember(ctx, tm.ID, "A", &profile, nil); err != nil || got.Profile != "q" {
		t.Fatalf("profile change = %+v %v", got, err)
	}
	if members, _ := st.Members(ctx, tm.ID); members[0].Profile != "q" || members[0].Description != desc {
		t.Fatalf("stored member = %+v", members[0])
	}
}

// A database created before members could leave, and before every request
// ran as an isolated task, is upgraded in place: its history stays readable
// and its unfinished requests of the removed mode end with a note.
func TestOpenUpgradesAnOlderDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "team.sqlite3")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	tm, err := st.CreateTeam(context.Background(), "k", "T", "goal", []store.NewMember{{Name: "A", Profile: "p"}, {Name: "B", Profile: "p"}, {Name: "C", Profile: "p"}})
	if err != nil {
		t.Fatal(err)
	}
	old := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "historical task", RequestKey: "old"})
	if _, err = st.Finish(context.Background(), old.ID, team.StatusCompleted, "historical answer", ""); err != nil {
		t.Fatal(err)
	}
	stuck := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "B", Text: "unfinished task", RequestKey: "stuck"})
	st.Close()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`ALTER TABLE members DROP COLUMN removed_at`); err != nil {
		t.Fatal(err)
	}
	for _, migration := range []string{`DROP INDEX jobs_scope`, `DROP TABLE task_artifact_leases`, `DROP TABLE task_policies`, `ALTER TABLE jobs DROP COLUMN scope_id`, `ALTER TABLE jobs DROP COLUMN approval_version`, `ALTER TABLE jobs DROP COLUMN profile`,
		`ALTER TABLE teams ADD COLUMN state_revision INTEGER NOT NULL DEFAULT 0`, `ALTER TABLE members ADD COLUMN session_id TEXT NOT NULL DEFAULT ''`,
		`CREATE TABLE messages (seq INTEGER PRIMARY KEY, text TEXT)`, `CREATE TABLE state_entries (id TEXT PRIMARY KEY)`} {
		if _, err = db.Exec(migration); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	if st, err = store.Open(path); err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	db, err = sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	var tables int
	if err = db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('messages','state_entries')`).Scan(&tables); err != nil || tables != 0 {
		t.Fatalf("legacy tables left: %d %v", tables, err)
	}
	db.Close()
	snapshot, err := st.Task(context.Background(), old.ID)
	if err != nil || snapshot.Status != team.StatusCompleted || snapshot.Policy.Access != "" || snapshot.Answer == nil || snapshot.Answer.Result == nil || *snapshot.Answer.Result != "historical answer" {
		t.Fatalf("upgraded history %+v %v", snapshot, err)
	}
	if j, err := st.Job(context.Background(), stuck.ID); err != nil || j.Status != team.StatusFailed || !strings.Contains(j.Error, "submit it again") {
		t.Fatalf("unfinished legacy job %+v %v", j, err)
	}
	if unfinished, _ := st.Unfinished(context.Background()); len(unfinished) != 0 {
		t.Fatalf("legacy jobs left for the scheduler: %+v", unfinished)
	}
	if _, err = st.CreateTeam(context.Background(), "k2", "T2", "goal", []store.NewMember{{Name: "A", Profile: "p"}, {Name: "B", Profile: "p"}}); err != nil {
		t.Fatalf("create after upgrade: %v", err)
	}
	if _, err = st.RemoveMember(context.Background(), tm.ID, "C"); err != nil {
		t.Fatal(err)
	}
	if members, _ := st.Members(context.Background(), tm.ID); len(members) != 2 {
		t.Fatalf("members after upgrade = %d", len(members))
	}
}

// A long answer is kept whole; listings and the receipt carry an excerpt
// that says how to read the rest.
func TestLongAnswersAreKeptWhole(t *testing.T) {
	st, tm, m := open(t)
	ctx := context.Background()
	parent := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "start", RequestKey: "u"})
	run(t, st, parent.ID)
	peer := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "B", SourceMemberID: m[0].ID, Text: "report", RequestKey: "p"})
	answer := strings.Repeat("长报告。", 3000) // 36,000 bytes
	done, err := st.Finish(ctx, peer.ID, team.StatusCompleted, answer, "")
	if err != nil {
		t.Fatal(err)
	}
	if !done.ResultTruncated || len(*done.Result) > team.ResultBytes+200 {
		t.Fatalf("excerpt: truncated %v, %d bytes", done.ResultTruncated, len(*done.Result))
	}
	if full, _ := st.Output(ctx, peer.ID); full != answer {
		t.Fatalf("output has %d of %d bytes", len(full), len(answer))
	}
	jobs, _ := st.Jobs(ctx, tm.ID)
	receipt := jobs[len(jobs)-1]
	if receipt.Kind != team.KindReceipt || !strings.Contains(receipt.Text, `"result_truncated":true`) || len(receipt.Text) > team.ResultBytes+500 {
		t.Fatalf("receipt: %s, %d bytes", receipt.Kind, len(receipt.Text))
	}
}

// A long-lived team is not capped by its history: finished requests do not
// count. Only the backlog of unfinished requests members sent is bounded.
func TestOnlyUnfinishedPeerRequestsAreBounded(t *testing.T) {
	st, tm, m := open(t)
	ctx := context.Background()
	for i := 0; i < 150; i++ {
		j := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "task", RequestKey: fmt.Sprint("u", i)})
		if _, err := st.Finish(ctx, j.ID, team.StatusCompleted, "done", ""); err != nil {
			t.Fatal(err)
		}
	}
	// Two chains, each within its own limit, fill the team's backlog.
	var first team.Job
	sent := 0
	for _, sender := range []team.Member{m[1], m[2]} {
		root := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: sender.Name, Text: "lead", RequestKey: "root-" + sender.Name})
		run(t, st, root.ID)
		for i := 0; i < team.MaxChainRequests-1 && sent < team.MaxPendingFromPeers; i++ {
			j := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "A", SourceMemberID: sender.ID, Text: "help", RequestKey: fmt.Sprint("p", sent)})
			if sent == 0 {
				first = j
			}
			sent++
		}
	}
	over := store.EnqueueRequest{TeamID: tm.ID, Member: "A", SourceMemberID: m[2].ID, Text: "help", RequestKey: "over"}
	if _, _, err := st.Enqueue(ctx, fill(t, st, over)); !errors.Is(err, team.ErrInvalid) {
		t.Fatalf("request beyond the backlog = %v", err)
	}
	// The user can still queue work, and a finished peer request frees room.
	enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "C", Text: "from the user", RequestKey: "u-extra"})
	if _, err := st.Finish(ctx, first.ID, team.StatusCompleted, "done", ""); err != nil {
		t.Fatal(err)
	}
	enqueue(t, st, over)
}

// A task's answer is its root member's last turn once every handoff has
// finished, which is the turn that read the peer's receipt.
func TestTaskAnswerWaitsForTheWholeChain(t *testing.T) {
	st, tm, m := open(t)
	ctx := context.Background()
	root := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "capital of France?", RequestKey: "u"})
	run(t, st, root.ID)
	peer := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "B", SourceMemberID: m[0].ID, Text: "confirm", RequestKey: "p"})
	if _, err := st.Finish(ctx, root.ID, team.StatusCompleted, "Asked B to confirm.", ""); err != nil {
		t.Fatal(err)
	}
	if task, _ := st.Task(ctx, root.ID); task.Status != team.StatusRunning || task.Answer != nil {
		t.Fatalf("task with a pending handoff = %s, answer %v", task.Status, task.Answer)
	}
	if _, err := st.Finish(ctx, peer.ID, team.StatusCompleted, "Paris.", ""); err != nil {
		t.Fatal(err)
	}
	task, _ := st.Task(ctx, root.ID)
	if task.Status != team.StatusRunning {
		t.Fatalf("task with a queued receipt = %s", task.Status)
	}
	jobs, _ := st.Jobs(ctx, tm.ID)
	receipt := jobs[len(jobs)-1]
	if _, err := st.Finish(ctx, receipt.ID, team.StatusCompleted, "Paris, confirmed by B.", ""); err != nil {
		t.Fatal(err)
	}
	task, _ = st.Task(ctx, root.ID)
	if task.Status != team.StatusCompleted || task.Answer == nil || task.Answer.ID != receipt.ID {
		t.Fatalf("finished task = %s, answer %+v", task.Status, task.Answer)
	}
}

// A sender stops waiting for an overdue handoff: it gets a timeout receipt
// with the latest partial answer, and the request with its own handoffs is
// cancelled. No late receipt follows.
func TestOverdueHandoffsTimeOut(t *testing.T) {
	st, tm, m := open(t)
	ctx := context.Background()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	st.SetClock(func() time.Time { return now })
	root := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "start", RequestKey: "u"})
	run(t, st, root.ID)
	if _, _, err := st.Enqueue(ctx, fill(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "C", SourceMemberID: m[0].ID, Text: "x", RequestKey: "bad", TimeoutMinutes: team.MaxHandoffMinutes + 1})); !errors.Is(err, team.ErrInvalid) {
		t.Fatalf("oversized timeout = %v", err)
	}
	slow := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "B", SourceMemberID: m[0].ID, Text: "slow", RequestKey: "p1"})
	quick := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "C", SourceMemberID: m[0].ID, Text: "quick", RequestKey: "p2", TimeoutMinutes: 5})
	if _, err := st.Finish(ctx, root.ID, team.StatusCompleted, "asked B and C", ""); err != nil {
		t.Fatal(err)
	}
	run(t, st, slow.ID)
	nested := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "C", SourceMemberID: m[1].ID, Text: "nested", RequestKey: "p3"})
	if _, err := st.Finish(ctx, slow.ID, team.StatusCompleted, "B partial", ""); err != nil {
		t.Fatal(err)
	}
	run(t, st, nested.ID)

	now = now.Add(4 * time.Minute)
	if n, err := st.ExpireHandoffs(ctx, time.Hour); err != nil || n != 0 {
		t.Fatalf("early expiry %d %v", n, err)
	}
	now = now.Add(2 * time.Minute)
	if n, err := st.ExpireHandoffs(ctx, time.Hour); err != nil || n != 1 {
		t.Fatalf("expired %d %v", n, err)
	}
	if j, _ := st.Job(ctx, quick.ID); j.Status != team.StatusCancelled || !j.TimedOut {
		t.Fatalf("quick request %s timed out %v", j.Status, j.TimedOut)
	}
	first, err := st.Job(ctx, team.Identity(quick.ID, "timeout"))
	if err != nil || first.MemberID != m[0].ID || first.ScopeID != root.ID || first.Kind != team.KindReceipt || !strings.Contains(first.Text, `"status":"timed_out"`) || strings.Contains(first.Text, "partial_result") {
		t.Fatalf("timeout receipt %+v %v", first, err)
	}

	now = now.Add(time.Hour)
	if n, err := st.ExpireHandoffs(ctx, time.Hour); err != nil || n != 1 {
		t.Fatalf("expired %d %v", n, err)
	}
	if j, _ := st.Job(ctx, nested.ID); j.Status != team.StatusCancelling || j.TimedOut {
		t.Fatalf("nested request %s timed out %v", j.Status, j.TimedOut)
	}
	second, err := st.Job(ctx, team.Identity(slow.ID, "timeout"))
	if err != nil || !strings.Contains(second.Text, `"partial_result":"B partial"`) {
		t.Fatalf("timeout receipt %+v %v", second, err)
	}
	for _, id := range []string{first.ID, second.ID} {
		run(t, st, id)
		if _, err := st.Finish(ctx, id, team.StatusCompleted, "continued without it", ""); err != nil {
			t.Fatal(err)
		}
		if id == first.ID {
			if tsk, err := st.Task(ctx, root.ID); err != nil || tsk.Answer != nil {
				t.Fatalf("answer escaped before the second receipt was processed: %+v %v", tsk, err)
			}
		}
	}
	task, _ := st.Task(ctx, root.ID)
	jobs, _ := st.Jobs(ctx, tm.ID)
	if task.Status != team.StatusCompleted || task.Answer == nil || task.Answer.ID != second.ID || task.Unfinished != 1 || len(jobs) != 6 {
		t.Fatalf("task %s with %d jobs", task.Status, len(jobs))
	}
	if _, err := st.Finish(ctx, nested.ID, team.StatusCompleted, "late answer", ""); err != nil {
		t.Fatal(err)
	}
	task, _ = st.Task(ctx, root.ID)
	if task.Unfinished != 0 || task.Answer == nil || task.Answer.ID != second.ID || task.Jobs != 6 {
		t.Fatalf("late reconciliation changed the answer: %+v", task)
	}
	if n, err := st.ExpireHandoffs(ctx, time.Hour); err != nil || n != 0 {
		t.Fatalf("expired again %d %v", n, err)
	}
}

func TestOpenIndexesOnlyUnsettledHandoffDeadlines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "team.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	now := time.Now().UTC()
	st.SetClock(func() time.Time { return now })
	tm, err := st.CreateTeam(ctx, "key", "Team", "Review", []store.NewMember{{Name: "A", Profile: "p"}, {Name: "B", Profile: "p"}, {Name: "C", Profile: "p"}})
	if err != nil {
		t.Fatal(err)
	}
	parent := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "root", RequestKey: "root"})
	run(t, st, parent.ID)
	peer := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "B", SourceMemberID: parent.MemberID, SourceScope: parent.ID, Text: "review", RequestKey: "review", TimeoutMinutes: 1})
	settled := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "C", SourceMemberID: parent.MemberID, SourceScope: parent.ID, Text: "quick", RequestKey: "quick"})
	if _, err := st.Finish(ctx, settled.ID, team.StatusCompleted, "quick", ""); err != nil {
		t.Fatal(err)
	}
	run(t, st, peer.ID)
	nested := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "C", SourceMemberID: peer.MemberID, SourceScope: peer.ID, Text: "still working", RequestKey: "nested"})
	if _, err := st.Finish(ctx, peer.ID, team.StatusCompleted, "partial", ""); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 30; i++ {
		enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "independent", RequestKey: fmt.Sprint(i)})
	}
	st.Close()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`DROP INDEX handoff_deadline; DROP INDEX handoff_default; ALTER TABLE jobs DROP COLUMN handoff_clock_ns`); err != nil {
		t.Fatal(err)
	}
	st, err = store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var total int
	if err := db.QueryRow(`SELECT count(*) FROM jobs WHERE handoff_clock_ns IS NOT NULL`).Scan(&total); err != nil || total != 2 {
		t.Fatalf("indexed %d handoffs after upgrade, want 2: %v", total, err)
	}
	now = now.Add(time.Minute)
	st.SetClock(func() time.Time { return now })
	if n, err := st.ExpireHandoffs(ctx, 0); err != nil || n != 1 {
		t.Fatalf("expired %d: %v", n, err)
	}
	if j, err := st.Job(ctx, peer.ID); err != nil || !j.TimedOut {
		t.Fatalf("completed turn with a pending child: %+v %v", j, err)
	}
	if j, err := st.Job(ctx, nested.ID); err != nil || j.Status != team.StatusCancelled {
		t.Fatalf("nested request: %+v %v", j, err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM jobs WHERE handoff_clock_ns IS NOT NULL`).Scan(&total); err != nil || total != 0 {
		t.Fatalf("%d clocks left after the subtree timed out: %v", total, err)
	}
}

// Retention removes only finished chains. A late retry of a removed
// request's key returns its old outcome instead of running it again.
func TestPurgedRequestsAreNotRepeated(t *testing.T) {
	st, tm, _ := open(t)
	ctx := context.Background()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	st.SetClock(func() time.Time { return now })
	old := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "old task", RequestKey: "old"})
	if _, err := st.Finish(ctx, old.ID, team.StatusCompleted, "old answer", ""); err != nil {
		t.Fatal(err)
	}
	pending := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "B", Text: "still queued", RequestKey: "pending"})
	now = now.Add(48 * time.Hour)
	if n, err := st.Purge(ctx, now.Add(-24*time.Hour)); err != nil || n != 1 {
		t.Fatalf("purged %d chains, %v", n, err)
	}
	if _, err := st.Job(ctx, old.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("purged job = %v", err)
	}
	if _, err := st.Job(ctx, pending.ID); err != nil {
		t.Fatalf("unfinished job was purged: %v", err)
	}
	again, created, err := st.Enqueue(ctx, fill(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "old task", RequestKey: "old"}))
	if err != nil || created || again.ID != old.ID || again.Status != team.StatusCompleted {
		t.Fatalf("late retry = %+v %v %v", again, created, err)
	}
	if _, err := st.Job(ctx, old.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("the late retry ran the request again")
	}
	if _, _, err = st.Enqueue(ctx, fill(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "different", RequestKey: "old"})); !errors.Is(err, team.ErrInvalid) {
		t.Fatalf("reused key = %v", err)
	}
}

func TestMCPSecretPersistsAcrossReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "team.sqlite3")
	ctx := context.Background()
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	first, err := st.MCPSecret(ctx)
	if err != nil || len(first) != 32 {
		t.Fatalf("MCPSecret = len %d, err %v", len(first), err)
	}
	second, err := st.MCPSecret(ctx)
	if err != nil || !bytes.Equal(first, second) {
		t.Fatalf("MCPSecret changed in same store: err=%v", err)
	}
	_ = st.Close()

	reopened, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	third, err := reopened.MCPSecret(ctx)
	if err != nil || !bytes.Equal(first, third) {
		t.Fatalf("MCPSecret changed across reopen: err=%v", err)
	}
}

func TestJobToolCallsUpsertTaskQueryAndPurge(t *testing.T) {
	st, tm, _ := open(t)
	ctx := context.Background()
	j := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "inspect repo", RequestKey: "tools-1"})
	t0 := time.Date(2026, 12, 12, 1, 0, 0, 0, time.UTC)
	t1 := t0.Add(2 * time.Second)

	if err := st.UpsertToolCalls(ctx, j.ID, []team.ToolCall{
		{Seq: 1, CallID: "c1", Name: "read_file", Status: "in_progress", Summary: "README.md", StartedAt: &t0},
	}); err != nil {
		t.Fatal(err)
	}
	active, err := st.ActiveJobToolCalls(ctx)
	if err != nil || len(active) != 1 || len(active[0].ToolCalls) != 1 || active[0].ToolCalls[0].Status != "in_progress" {
		t.Fatalf("ActiveJobToolCalls = %+v, err=%v", active, err)
	}

	// Idempotent update preserves started_at and updates status/completed_at; adds second failed tool.
	if err := st.UpsertToolCalls(ctx, j.ID, []team.ToolCall{
		{Seq: 1, CallID: "c1", Name: "read_file", Status: "completed", CompletedAt: &t1},
		{Seq: 2, CallID: "c2", Name: "bash", Status: "failed", ReceiptState: "not_executed", Summary: "rm -rf", Error: "permission denied", StartedAt: &t1, CompletedAt: &t1},
	}); err != nil {
		t.Fatal(err)
	}
	task, err := st.Task(ctx, j.Root)
	if err != nil {
		t.Fatal(err)
	}
	if len(task.Steps) != 1 || !task.Steps[0].ToolsUsed || len(task.Steps[0].ToolCalls) != 2 {
		t.Fatalf("task steps = %+v", task.Steps)
	}
	c1, c2 := task.Steps[0].ToolCalls[0], task.Steps[0].ToolCalls[1]
	if c1.Status != "completed" || c1.Summary != "README.md" || c1.StartedAt == nil || !c1.StartedAt.Equal(t0) || c1.CompletedAt == nil || !c1.CompletedAt.Equal(t1) {
		t.Fatalf("c1 = %+v", c1)
	}
	if c2.Name != "bash" || c2.Status != "failed" || c2.ReceiptState != "not_executed" || c2.Error != "permission denied" {
		t.Fatalf("c2 = %+v", c2)
	}

	// Finishing clears from ActiveJobToolCalls; purging deletes job_tool_calls rows.
	if _, err := st.Finish(ctx, j.ID, team.StatusCompleted, "done", ""); err != nil {
		t.Fatal(err)
	}
	active, err = st.ActiveJobToolCalls(ctx)
	if err != nil || len(active) != 0 {
		t.Fatalf("finished job still in ActiveJobToolCalls: %+v %v", active, err)
	}
	if _, err := st.Purge(ctx, time.Now().UTC().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	remaining, err := st.JobToolCalls(ctx, j.ID)
	if err != nil || len(remaining) != 0 {
		t.Fatalf("tool calls survived purge: %+v %v", remaining, err)
	}
}
