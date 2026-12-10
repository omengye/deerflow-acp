package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/store"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

const writeOptions = `{"options":[{"kind":"allow_once","optionId":"one"},{"kind":"allow_always","optionId":"all"}]}`

func TestCancelWholeChainRacesWithAdmissionAndLateDelegation(t *testing.T) {
	ctx := context.Background()
	st, tm, m := open(t)
	root := enqueue(t, st, store.EnqueueRequest{TeamID: tm.ID, Member: "A", RequestKey: "root", Text: "review", Access: "review"})
	run(t, st, root.ID)
	send := func(name, key string) (team.Job, bool, error) {
		return st.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: name, SourceMemberID: m[0].ID, SourceScope: root.ScopeID, Text: key, RequestKey: key})
	}
	child, _, err := send("B", "started")
	if err != nil {
		t.Fatal(err)
	}
	sibling, _, err := send("C", "queued")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.Freeze(ctx, child.ID, "original-session", "frozen"); err != nil {
		t.Fatal(err)
	}
	before, err := st.Task(ctx, root.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = st.CancelTask(ctx, root.ID); err != nil {
		t.Fatal(err)
	}
	if again, _ := st.Job(ctx, sibling.ID); again.Status != team.StatusCancelled {
		t.Fatalf("queued sibling %s", again.Status)
	}
	if late, _, err := send("C", "late"); err == nil {
		t.Fatalf("accepted late child %+v", late)
	}
	if j, err := st.Admitted(ctx, child.ID, "r/user", "r"); err != nil || j.Status != team.StatusCancelling {
		t.Fatalf("lost admission %s %v", j.Status, err)
	}
	if _, err = st.Finish(ctx, child.ID, team.StatusCompleted, "Already finished.", ""); err != nil {
		t.Fatal(err)
	}
	if _, err = st.Finish(ctx, root.ID, team.StatusCancelled, "", "cancelled"); err != nil {
		t.Fatal(err)
	}
	end, err := st.Task(ctx, root.ID)
	if err != nil || end.Jobs != 3 || end.Outcomes[team.StatusCompleted] != 1 || end.Outcomes[team.StatusCancelled] != 2 || len(end.Receipts) != 0 || end.Unfinished != 0 {
		t.Fatalf("mixed outcome %+v %v", end, err)
	}
	if err = st.CancelTask(ctx, root.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = st.Finish(ctx, child.ID, team.StatusFailed, "", "duplicate"); err != nil {
		t.Fatal(err)
	}
	if dup, _ := st.Events(ctx, "", root.ID, end.Cursor, 10); len(dup) != 0 {
		t.Fatalf("duplicate finish/cancel appended events %+v", dup)
	}
	cursor := before.Cursor
	for cursor < end.Cursor {
		page, err := st.Events(ctx, "", root.ID, cursor, 1)
		if err != nil || len(page) != 1 || page[0].Seq <= cursor {
			t.Fatalf("cursor %d page %+v %v", cursor, page, err)
		}
		cursor = page[0].Seq
	}
	if _, _, err = st.Retry(ctx, sibling.ID); err == nil {
		t.Fatal("retry entered cancelled task")
	}
}

func TestApprovalInstanceRevocationAndWriterLease(t *testing.T) {
	ctx := context.Background()
	st, tm, _ := open(t)
	req := store.EnqueueRequest{TeamID: tm.ID, Member: "A", RequestKey: "edit", Text: "check", Access: "edit", Target: "report.txt", WriteKey: "canonical/report.txt"}
	j := enqueue(t, st, req)
	run(t, st, j.ID)
	first, err := st.WaitForInput(ctx, j.ID, writeOptions, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.Decide(ctx, j.ID, "all", first.ApprovalVersion); err == nil {
		t.Fatal("persistent grant allowed")
	}
	if _, err = st.Decide(ctx, j.ID, "one", first.ApprovalVersion); err != nil {
		t.Fatal(err)
	}
	if d, err := st.TakeDecision(ctx, j.ID, first.ApprovalVersion); err != nil || d != "one" {
		t.Fatalf("initial decision %q %v", d, err)
	}
	second, err := st.WaitForInput(ctx, j.ID, writeOptions, 1)
	if err != nil || second.ApprovalVersion <= first.ApprovalVersion {
		t.Fatal("repeated prompt reused its approval")
	}
	if _, err = st.Decide(ctx, j.ID, "one", first.ApprovalVersion); err == nil {
		t.Fatal("stale approval applied")
	}
	if _, err = st.Decide(ctx, j.ID, "one", second.ApprovalVersion); err != nil {
		t.Fatal(err)
	}
	if err = st.SetPolicy(ctx, j.ID, 1, "review", "", ""); err != nil {
		t.Fatal(err)
	}
	other := req
	other.RequestKey = "other"
	if _, _, err = st.Enqueue(ctx, other); err == nil {
		t.Fatal("concurrent writer acquired an unsettled artifact")
	}
	if d, err := st.TakeDecision(ctx, j.ID, second.ApprovalVersion); err != nil || d != "reject" {
		t.Fatalf("revoked grant: %q %v", d, err)
	}
	if _, err = st.Finish(ctx, j.ID, team.StatusCompleted, "reviewed", ""); err != nil {
		t.Fatal(err)
	}
	otherJob := enqueue(t, st, other)
	run(t, st, otherJob.ID)
	wait, err := st.WaitForInput(ctx, otherJob.ID, writeOptions, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.Decide(ctx, otherJob.ID, "one", wait.ApprovalVersion); err != nil {
		t.Fatal(err)
	}
	if err = st.CancelTask(ctx, otherJob.ID); err != nil {
		t.Fatal(err)
	}
	if d, err := st.TakeDecision(ctx, otherJob.ID, wait.ApprovalVersion); err != nil || d != "" {
		t.Fatalf("cancelled grant %q %v", d, err)
	}
	if _, err = st.Decide(ctx, otherJob.ID, "one", wait.ApprovalVersion); err == nil {
		t.Fatal("late decision accepted")
	}
	if err = st.Accept(ctx, j.ID, 1, "checked", ""); err == nil {
		t.Fatal("accepted stale policy")
	}
	if err = st.Accept(ctx, j.ID, 2, "checked", ""); err != nil {
		t.Fatal(err)
	}
	done, _ := st.Task(ctx, j.ID)
	if done.Policy.Acceptance != "accepted" || done.Policy.Evidence != "checked" {
		t.Fatalf("accepted policy %+v", done.Policy)
	}
	if err = st.Accept(ctx, j.ID, 2, "checked", ""); err != nil {
		t.Fatal(err)
	}
	if d, _ := st.Task(ctx, j.ID); d.Cursor != done.Cursor {
		t.Fatal("duplicate acceptance appended an event")
	}
	if _, err = st.Purge(ctx, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, created, err := st.Enqueue(ctx, req); err != nil || created {
		t.Fatalf("original intent after retention %v %v", created, err)
	}
	req.Access, req.Target, req.WriteKey = "review", "", ""
	if _, _, err = st.Enqueue(ctx, req); err == nil {
		t.Fatal("retention lost original permissions")
	}
}
