package agents

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
)

func TestForegroundAttemptRequiresExactJoinedWait(t *testing.T) {
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "roles.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Unix(100, 0)
	reopen := func() *Controller {
		t.Helper()
		c, err := NewController(db.DB())
		if err != nil {
			t.Fatal(err)
		}
		c.now = func() time.Time { return now }
		return c
	}
	c := reopen()
	ctx := t.Context()
	in := invocation(ForegroundRoleID("run", "", "delegate"))
	task := ForegroundTask{RunID: "run", CallID: "delegate", OperationID: "counted"}
	start := func(in Invocation, task ForegroundTask, want error) *Attempt {
		t.Helper()
		a, err := c.BeginForegroundAttempt(ctx, in, task, 1, 1, time.Minute)
		if !errors.Is(err, want) {
			t.Fatalf("begin %+v: got %v, want %v", task, err, want)
		}
		return a
	}
	resume := task
	resume.Resume = true
	start(in, resume, ErrInvocationConflict)
	a := start(in, task, nil)
	lease := WithForegroundAttempt(ctx, a)
	checkLease := func(role string, want error) {
		t.Helper()
		tx, err := db.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err = CheckForegroundAttemptTx(lease, tx, in.RootID, role); !errors.Is(err, want) {
			t.Fatalf("check lease %q: got %v, want %v", role, err, want)
		}
	}
	checkLease(in.ID, nil)
	checkLease("other", ErrAttemptConflict)
	if err = a.RecordState(ctx, "running", nil); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Second)
	start(in, task, ErrInvocationConflict)
	start(in, resume, ErrInvocationConflict)
	if err = a.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	start(in, resume, ErrInvocationConflict)
	if err = a.RecordState(ctx, "waiting_input", nil); err != nil {
		t.Fatal(err)
	}
	now = now.Add(24 * time.Hour)
	c = reopen()
	stale := resume
	stale.OperationID = "different"
	start(in, stale, ErrInvocationConflict)
	changed := in
	changed.Spec.Version = "v2"
	start(changed, resume, ErrInvocationConflict)
	b := start(in, resume, nil)
	checkLease(in.ID, ErrAttemptConflict)
	if b.Remaining() != 58*time.Second || b.ID() == a.ID() {
		t.Fatalf("remaining=%v attempt=%s", b.Remaining(), b.ID())
	}
	start(in, resume, ErrInvocationConflict)
	if err = a.RecordState(ctx, "waiting_input", nil); !errors.Is(err, ErrAttemptConflict) {
		t.Fatalf("stale owner replaced later attempt: %v", err)
	}
	if err = b.RecordState(ctx, "running", nil); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	if err = b.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	if err = b.RecordState(ctx, "completed", nil); err != nil {
		t.Fatal(err)
	}
	c = reopen()
	start(in, task, ErrInvocationConflict)
	start(in, resume, ErrInvocationConflict)
	if got, err := c.Elapsed(ctx, in.ID); err != nil || got != 3*time.Second {
		t.Fatalf("elapsed=%s err=%v", got, err)
	}
	if err = c.Register(ctx, invocation("extra"), 1, 1); !errors.Is(err, ErrTaskLimit) {
		t.Fatalf("task cap reset: %v", err)
	}
}

func TestForegroundAttemptFencesParentAndStop(t *testing.T) {
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "roles.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c, err := NewController(db.DB())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(200, 0)
	c.now = func() time.Time { return now }
	ctx := t.Context()
	parent := invocation(ForegroundRoleID("run", "", "parent"))
	a, err := c.BeginForegroundAttempt(ctx, parent, ForegroundTask{RunID: "run", CallID: "parent", OperationID: "op1"}, 1, 2, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	child := invocation(ForegroundRoleID("run", parent.ID, "child"))
	child.Depth, child.ParentID = 2, parent.ID
	next := ForegroundTask{RunID: "run", CallID: "child", OperationID: "op2", Parent: a}
	now = now.Add(timeLease)
	if _, err = c.BeginForegroundAttempt(ctx, child, next, 1, 2, time.Minute); !errors.Is(err, ErrAttemptConflict) {
		t.Fatalf("expired parent admitted child: %v", err)
	}
	if err = a.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	if err = a.RecordState(ctx, "waiting_input", nil); err != nil {
		t.Fatal(err)
	}
	if _, err = db.DB().ExecContext(ctx, `INSERT INTO harness_task_tree_stops(root_id,node_id,created_at) VALUES(?,?,?)`, parent.RootID, parent.ID, "now"); err != nil {
		t.Fatal(err)
	}
	if _, err = c.BeginForegroundAttempt(ctx, parent, ForegroundTask{RunID: "run", CallID: "parent", OperationID: "op1", Resume: true}, 1, 2, time.Minute); !errors.Is(err, ErrStopped) {
		t.Fatalf("stopped role admitted: %v", err)
	}
}
