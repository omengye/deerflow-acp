package store_test

import (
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

func enqueue(t *testing.T, st *store.Store, r store.EnqueueRequest) team.Job {
	t.Helper()
	j, _, err := st.Enqueue(context.Background(), r)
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
	again, created, err := st.Enqueue(context.Background(), store.EnqueueRequest{TeamID: tm.ID, Member: "a", Text: "task", RequestKey: "r1"})
	if err != nil || created || again.ID != first.ID {
		t.Fatalf("retry = %v %v %v", again.ID, created, err)
	}
	if _, _, err = st.Enqueue(context.Background(), store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "other", RequestKey: "r1"}); !errors.Is(err, team.ErrInvalid) {
		t.Fatalf("key reuse = %v", err)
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
	_, _, err := st.Enqueue(context.Background(), store.EnqueueRequest{TeamID: tm.ID, Member: "C", SourceMemberID: m[0].ID, Text: "one too many", RequestKey: "over"})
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

// A stale writer gets a conflict with the current entry instead of
// overwriting it, and an identical retry does not add a revision.
func TestStateUpdatesDetectConflicts(t *testing.T) {
	st, tm, m := open(t)
	ctx := context.Background()
	pub, err := st.Publish(ctx, tm.ID, m[0].ID, "plan-1", "plan", "Plan", "Research first.")
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := st.Publish(ctx, tm.ID, m[0].ID, "plan-1", "plan", "Plan", "Research first."); again.Entry.ID != pub.Entry.ID || again.Revision != pub.Revision {
		t.Fatalf("publish retry = %+v", again)
	}
	first, err := st.Update(ctx, tm.ID, m[1].ID, pub.Entry.ID, 1, "Plan", "Research, then review.", "active")
	if err != nil || !*first.Updated || first.Entry.Revision != 2 || first.Entry.UpdatedBy != m[1].ID {
		t.Fatalf("update = %+v, %v", first, err)
	}
	retry, _ := st.Update(ctx, tm.ID, m[1].ID, pub.Entry.ID, 1, "Plan", "Research, then review.", "active")
	if !*retry.Updated || retry.Entry.Revision != 2 || retry.Revision != first.Revision {
		t.Fatalf("identical retry = %+v", retry)
	}
	stale, _ := st.Update(ctx, tm.ID, m[2].ID, pub.Entry.ID, 1, "Plan", "Skip research.", "active")
	if *stale.Updated || !*stale.Conflict || stale.Entry.Content != "Research, then review." {
		t.Fatalf("stale update = %+v", stale)
	}
}

// A publication that would exceed the state budget rolls back completely.
func TestStateBudgetRollsBack(t *testing.T) {
	st, tm, m := open(t)
	ctx := context.Background()
	content := strings.Repeat("长", 1000) // 3,000 UTF-8 bytes; 2,000-byte content cap applies
	if _, err := st.Publish(ctx, tm.ID, m[0].ID, "x", "finding", "Big", content); !errors.Is(err, team.ErrInvalid) {
		t.Fatalf("oversized content = %v", err)
	}
	filler := strings.Repeat("x", 1000)
	var err error
	for i := 0; err == nil && i < team.MaxStateEntries; i++ {
		_, err = st.Publish(ctx, tm.ID, m[0].ID, fmt.Sprint("f", i), "finding", "Finding", filler)
	}
	if !errors.Is(err, team.ErrInvalid) {
		t.Fatalf("budget was not enforced: %v", err)
	}
	tmNow, _ := st.Team(ctx, tm.ID)
	entries, _ := st.StateEntries(ctx, tm.ID)
	if int64(len(entries)) != tmNow.StateRevision {
		t.Fatalf("rejected publication left %d entries at revision %d", len(entries), tmNow.StateRevision)
	}
}

// The shared record keeps only the newest messages.
func TestMessagesAreRetainedUpToTheLimit(t *testing.T) {
	st, tm, _ := open(t)
	ctx := context.Background()
	// Each request and its result add one message: 120 in total.
	for i := 0; i < 60; i++ {
		j := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: fmt.Sprint("task ", i), RequestKey: fmt.Sprint(i)})
		if _, err := st.Finish(ctx, j.ID, team.StatusCompleted, fmt.Sprint("answer ", i), ""); err != nil {
			t.Fatal(err)
		}
	}
	msgs, _ := st.Messages(ctx, tm.ID)
	if len(msgs) != team.MaxRetainedMessages || msgs[0].Text != "task 10" {
		t.Fatalf("retained %d, oldest %q", len(msgs), msgs[0].Text)
	}
}

// A member can leave only when no work is addressed to it and the team keeps
// its minimum size; once gone it can neither receive nor send requests.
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
	if _, err := st.RemoveMember(ctx, tm.ID, "B"); !errors.Is(err, team.ErrInvalid) {
		t.Fatalf("removing below the minimum = %v", err)
	}
	if _, _, err := st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: "C", Text: "more", RequestKey: "2"}); !errors.Is(err, team.ErrInvalid) {
		t.Fatalf("request to a removed member = %v", err)
	}
	if _, _, err := st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: "A", SourceMemberID: m[2].ID, Text: "from C", RequestKey: "3"}); !errors.Is(err, team.ErrInvalid) {
		t.Fatalf("request from a removed member = %v", err)
	}
}

// A returning member keeps its ID, so its history stays attributed, but
// starts a new conversation.
func TestReturningMemberStartsANewConversation(t *testing.T) {
	st, tm, m := open(t)
	ctx := context.Background()
	if err := st.SetMemberSession(ctx, tm.ID, m[2].ID, "old-session"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RemoveMember(ctx, tm.ID, "C"); err != nil {
		t.Fatal(err)
	}
	back, created, err := st.AddMember(ctx, tm.ID, store.NewMember{Name: "C", Profile: "q", Description: "returns"})
	if err != nil || !created {
		t.Fatalf("add back = %v %v", created, err)
	}
	if back.ID != m[2].ID || back.SessionID != "" {
		t.Fatalf("returning member = %+v", back)
	}
	members, _ := st.Members(ctx, tm.ID)
	if got := members[len(members)-1]; got.Name != "C" || got.Profile != "q" || got.SessionID != "" {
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
	peer := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "B", SourceMemberID: m[2].ID, Text: "check", RequestKey: "p"})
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
}

// A description can change while the member works; moving it to another
// profile, which is another daemon, waits until it is idle and drops the
// old conversation.
func TestProfileChangeNeedsAnIdleMember(t *testing.T) {
	st, tm, m := open(t)
	ctx := context.Background()
	if err := st.SetMemberSession(ctx, tm.ID, m[0].ID, "session-p"); err != nil {
		t.Fatal(err)
	}
	j := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "task", RequestKey: "1"})
	desc, profile := "lead reviewer", "q"
	if got, err := st.UpdateMember(ctx, tm.ID, "A", nil, &desc); err != nil || got.Description != desc || got.SessionID != "session-p" {
		t.Fatalf("description update = %+v %v", got, err)
	}
	if _, err := st.UpdateMember(ctx, tm.ID, "A", &profile, nil); !errors.Is(err, team.ErrInvalid) {
		t.Fatalf("profile change while busy = %v", err)
	}
	if _, err := st.Finish(ctx, j.ID, team.StatusCompleted, "done", ""); err != nil {
		t.Fatal(err)
	}
	if got, err := st.UpdateMember(ctx, tm.ID, "A", &profile, nil); err != nil || got.Profile != "q" || got.SessionID != "" {
		t.Fatalf("profile change = %+v %v", got, err)
	}
	if members, _ := st.Members(ctx, tm.ID); members[0].Profile != "q" || members[0].SessionID != "" || members[0].Description != desc {
		t.Fatalf("stored member = %+v", members[0])
	}
}

// A database created before members could leave is upgraded in place.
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
	st.Close()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`ALTER TABLE members DROP COLUMN removed_at`); err != nil {
		t.Fatal(err)
	}
	for _, migration := range []string{`DROP TABLE task_artifact_leases`, `DROP TABLE task_policies`, `ALTER TABLE jobs DROP COLUMN scope_id`, `ALTER TABLE jobs DROP COLUMN approval_version`, `ALTER TABLE jobs DROP COLUMN profile`} {
		if _, err = db.Exec(migration); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	if st, err = store.Open(path); err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	snapshot, err := st.Task(context.Background(), old.ID)
	if err != nil || snapshot.Status != team.StatusCompleted || snapshot.Policy.Access != "" || snapshot.Answer == nil || snapshot.Answer.Result == nil || *snapshot.Answer.Result != "historical answer" {
		t.Fatalf("upgraded history %+v %v", snapshot, err)
	}
	if _, err = st.RemoveMember(context.Background(), tm.ID, "C"); err != nil {
		t.Fatal(err)
	}
	if members, _ := st.Members(context.Background(), tm.ID); len(members) != 2 {
		t.Fatalf("members after upgrade = %d", len(members))
	}
}

// A long answer is kept whole; listings, messages and the receipt carry an
// excerpt that says how to read the rest.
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
	// B is idle, so each request it sends starts its own chain.
	var first team.Job
	for i := 0; i < team.MaxPendingFromPeers; i++ {
		j := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "C", SourceMemberID: m[1].ID, Text: "help", RequestKey: fmt.Sprint("p", i)})
		if i == 0 {
			first = j
		}
	}
	over := store.EnqueueRequest{TeamID: tm.ID, Member: "C", SourceMemberID: m[1].ID, Text: "help", RequestKey: "over"}
	if _, _, err := st.Enqueue(ctx, over); !errors.Is(err, team.ErrInvalid) {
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
	again, created, err := st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "old task", RequestKey: "old"})
	if err != nil || created || again.ID != old.ID || again.Status != team.StatusCompleted {
		t.Fatalf("late retry = %+v %v %v", again, created, err)
	}
	if _, err := st.Job(ctx, old.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("the late retry ran the request again")
	}
	if _, _, err = st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "different", RequestKey: "old"}); !errors.Is(err, team.ErrInvalid) {
		t.Fatalf("reused key = %v", err)
	}
}

// Retrying a failed job queues one new attempt in the same chain, outside
// the chain's peer limit; retrying it again returns that attempt.
func TestRetryQueuesOneAttemptInTheChain(t *testing.T) {
	st, tm, m := open(t)
	ctx := context.Background()
	root := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "A", Text: "start", RequestKey: "u"})
	run(t, st, root.ID)
	var failed team.Job
	for i := 1; i < team.MaxChainRequests; i++ {
		j := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "B", SourceMemberID: m[0].ID, Text: "part", RequestKey: fmt.Sprint("p", i)})
		if i == 1 {
			failed = j
		}
	}
	if _, err := st.Finish(ctx, failed.ID, team.StatusFailed, "", "model unavailable"); err != nil {
		t.Fatal(err)
	}
	retry, created, err := st.Retry(ctx, failed.ID)
	if err != nil || !created {
		t.Fatalf("retry = %v %v", created, err)
	}
	if retry.Root != root.ID || retry.RetryOf != failed.ID || retry.SourceMemberID != m[0].ID || retry.Status != team.StatusQueued || retry.Text != failed.Text {
		t.Fatalf("retry job = %+v", retry)
	}
	if again, created, _ := st.Retry(ctx, failed.ID); created || again.ID != retry.ID {
		t.Fatalf("second retry = %s %v", again.ID, created)
	}
	if _, _, err = st.Retry(ctx, root.ID); !errors.Is(err, team.ErrInvalid) {
		t.Fatalf("retrying a running job = %v", err)
	}
}
