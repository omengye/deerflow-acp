package skillmaintenance

import (
	"context"
	"errors"
	"testing"
	"time"
)

func publishTable(t *testing.T, f *fixture) {
	t.Helper()
	if _, err := f.db.DB().Exec(`CREATE TABLE published(job_id TEXT PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
}

func publishedCount(t *testing.T, f *fixture, id string) int {
	t.Helper()
	var n int
	if err := f.db.DB().QueryRow(`SELECT count(*) FROM published WHERE job_id=?`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A result published by a handler must never be observable while its job
// still reads as running: completion commits in the same transaction.
func TestCompleteTxPublishesResultAndCompletionAtomically(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, policy())
	f.store.now = time.Now
	publishTable(t, f)
	j := enqueue(t, f.store, "atomic")
	ran, err := f.store.RunOne(ctx, func(ctx context.Context, job Job) (string, bool) {
		tx, err := f.db.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Error(err)
			return "storage_error", true
		}
		defer tx.Rollback()
		if _, err = tx.ExecContext(ctx, `INSERT INTO published VALUES(?)`, job.ID); err != nil {
			t.Error(err)
			return "storage_error", true
		}
		if err = CompleteTx(ctx, tx, job.ID); err != nil {
			t.Error(err)
			return "storage_error", true
		}
		if err = tx.Commit(); err != nil {
			t.Error(err)
			return "storage_error", true
		}
		// This is the former race window: the handler has published but the
		// worker has not run Finish yet.
		state, err := f.store.Get(ctx, job.ID)
		if err != nil || state.State != "completed" || publishedCount(t, f, job.ID) != 1 {
			t.Errorf("published result visible with job %+v %v", state, err)
		}
		// A late cancellation observed by the worker cannot undo a committed
		// completion.
		return "cancelled", true
	})
	if err != nil || !ran {
		t.Fatal(ran, err)
	}
	state, err := f.store.Get(ctx, j.ID)
	if err != nil || state.State != "completed" || state.ErrorCode != "" || state.Attempts != 1 {
		t.Fatalf("worker finish changed a committed completion %+v %v", state, err)
	}
}

func TestCompleteTxRolledBackWithPublicationLeavesWorkerFinish(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, policy())
	f.store.now = time.Now
	publishTable(t, f)
	j := enqueue(t, f.store, "rollback")
	ran, err := f.store.RunOne(ctx, func(ctx context.Context, job Job) (string, bool) {
		tx, err := f.db.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Error(err)
			return "storage_error", true
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO published VALUES(?)`, job.ID); err != nil {
			t.Error(err)
		}
		if err = CompleteTx(ctx, tx, job.ID); err != nil {
			t.Error(err)
		}
		_ = tx.Rollback()
		state, err := f.store.Get(ctx, job.ID)
		if err != nil || state.State != "running" || publishedCount(t, f, job.ID) != 0 {
			t.Errorf("rolled-back publication leaked %+v %v", state, err)
		}
		return "model_failed", true
	})
	if err != nil || !ran {
		t.Fatal(ran, err)
	}
	state, err := f.store.Get(ctx, j.ID)
	if err != nil || state.State != "retry" || state.ErrorCode != "model_failed" {
		t.Fatalf("worker finish skipped after rollback %+v %v", state, err)
	}
}

func TestCompleteTxRequiresTheLiveClaim(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, policy())
	j := enqueue(t, f.store, "guarded")
	c := claim(t, f.store)
	try := func(ctx context.Context, id string) error {
		tx, err := f.db.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		return CompleteTx(ctx, tx, id)
	}
	if err := try(ctx, j.ID); !errors.Is(err, ErrConflict) {
		t.Fatal("completed without a worker claim", err)
	}
	work := WithBroker(ctx, f.store.Broker(c))
	if err := try(work, "another-job"); !errors.Is(err, ErrConflict) {
		t.Fatal("claim completed a different job", err)
	}
	// An expired lease may be recovered by another worker; it cannot complete.
	f.now.Add(int64(leaseDuration + time.Second))
	if err := try(work, j.ID); !errors.Is(err, ErrConflict) {
		t.Fatal("expired lease completed the job", err)
	}
	if state, err := f.store.Get(ctx, j.ID); err != nil || state.State != "running" {
		t.Fatal(state, err)
	}
}

func TestFinishIsIdempotentOnlyForItsOwnCompletion(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, policy())
	j := enqueue(t, f.store, "idempotent")
	c := claim(t, f.store)
	if err := f.store.Finish(ctx, c, "", false); err != nil {
		t.Fatal(err)
	}
	if err := f.store.Finish(ctx, c, "cancelled", true); err != nil {
		t.Fatal("repeated finish of the same claim failed", err)
	}
	if state, err := f.store.Get(ctx, j.ID); err != nil || state.State != "completed" || state.ErrorCode != "" {
		t.Fatal(state, err)
	}

	// A stale claim whose lease was recovered must still conflict even after a
	// newer claim completed the job.
	other := enqueue(t, f.store, "stale")
	stale := claim(t, f.store)
	if stale.Job.ID != other.ID {
		t.Fatal("unexpected claim", stale.Job.ID)
	}
	// Expire the lease (recovered as retry, retry_ns=0) within the job deadline.
	f.now.Add(int64(leaseDuration + time.Second))
	fresh, ok, err := f.store.Claim(ctx)
	if err != nil || !ok || fresh.Job.ID != other.ID || fresh.Job.Attempts == stale.Job.Attempts {
		t.Fatalf("lease not recovered %+v %v %v", fresh.Job, ok, err)
	}
	if err = f.store.Finish(ctx, fresh, "", false); err != nil {
		t.Fatal(err)
	}
	if err = f.store.Finish(ctx, stale, "", false); !errors.Is(err, ErrConflict) {
		t.Fatal("stale claim treated as the completing claim", err)
	}
}
