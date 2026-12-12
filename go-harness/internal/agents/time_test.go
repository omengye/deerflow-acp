package agents

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
)

func TestRoleLeaseSamplesClockAfterWaitingForSQLite(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "lease-queue.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	db := store.DB()
	c, err := NewController(db)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	var clock atomic.Int64
	clock.Store(time.Unix(100, 0).UnixNano())
	c.now = func() time.Time { return time.Unix(0, clock.Load()) }
	if err := c.Register(ctx, invocation("a"), 1, 1); err != nil {
		t.Fatal(err)
	}
	queue := func(run func() error, advance time.Duration) error {
		t.Helper()
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		before := db.Stats().WaitCount
		result := make(chan error, 1)
		go func() { result <- run() }()
		deadline := time.Now().Add(3 * time.Second)
		for db.Stats().WaitCount == before {
			if time.Now().After(deadline) {
				t.Fatal("lease did not queue at the SQLite connection")
			}
			time.Sleep(time.Millisecond)
		}
		clock.Add(int64(advance))
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
		return <-result
	}
	var a *Attempt
	if err := queue(func() error {
		var beginErr error
		a, beginErr = c.BeginAttempt(ctx, "a", 0)
		return beginErr
	}, 2*timeLease); err != nil {
		t.Fatal(err)
	}
	if err := a.Check(ctx); err != nil {
		t.Fatalf("new lease charged time spent waiting for its connection: %v", err)
	}
	if err := queue(func() error { return a.Heartbeat(ctx) }, timeLease); !errors.Is(err, ErrAttemptConflict) {
		t.Fatalf("queued heartbeat at the exact cutoff renewed expired work: %v", err)
	}
	if err := a.Check(ctx); !errors.Is(err, ErrAttemptConflict) {
		t.Fatalf("late heartbeat changed lease: %v", err)
	}
}

func TestConcurrentRoleAdmissionsPreserveHeartbeatAtThirteenCalls(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "parallel.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	db := store.DB()
	c, err := NewController(db)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	var clock atomic.Int64
	clock.Store(time.Unix(100, 0).UnixNano())
	c.now = func() time.Time { return time.Unix(0, clock.Load()) }
	var attempts []*Attempt
	for _, role := range []string{"a", "b"} {
		if err := c.Register(ctx, invocation(role), 2, 2); err != nil {
			t.Fatal(err)
		}
		a, err := c.BeginAttempt(ctx, role, 0)
		if err != nil {
			t.Fatal(err)
		}
		attempts = append(attempts, a)
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	const calls = 13
	n := calls + len(attempts)
	done := make(chan error, n)
	before := db.Stats().WaitCount
	for i := range calls {
		a := attempts[i%len(attempts)]
		go func() {
			tx, err := db.BeginTx(ctx, nil)
			if err == nil {
				err = a.CheckTx(ctx, tx)
				tx.Rollback()
			}
			done <- err
		}()
	}
	for _, a := range attempts {
		go func() { done <- a.Heartbeat(ctx) }()
	}
	deadline := time.Now().Add(3 * time.Second)
	for db.Stats().WaitCount-before < int64(n) {
		if time.Now().After(deadline) {
			t.Fatal("parallel admissions and renewals did not reach the writer")
		}
		time.Sleep(time.Millisecond)
	}
	step := attempts[0].HeartbeatInterval()
	clock.Add(int64(step))
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	for range n {
		if err := <-done; err != nil {
			t.Fatalf("lease failed under bounded writer contention: %v", err)
		}
	}
	clock.Add(int64(timeLease - step))
	for _, a := range attempts {
		if err := a.Check(ctx); err != nil {
			t.Fatalf("queued heartbeat did not extend beyond the original cutoff: %v", err)
		}
	}
}

func TestControllerTimeSettlementExcludesSuspensionAndUnionsActivity(t *testing.T) {
	for _, durable := range []bool{false, true} {
		t.Run(map[bool]string{false: "memory", true: "sqlite"}[durable], func(t *testing.T) {
			var db *sql.DB
			if durable {
				store, err := sqlite.Open(filepath.Join(t.TempDir(), "agents.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer store.Close()
				db = store.DB()
			}
			c, err := NewController(db)
			if err != nil {
				t.Fatal(err)
			}
			now := time.Unix(100, 0)
			c.now = func() time.Time { return now }
			ctx := context.Background()
			if err = c.Register(ctx, invocation("a"), 1, 1); err != nil {
				t.Fatal(err)
			}
			limit := 5 * timeLease
			a, err := c.BeginAttempt(ctx, "a", limit)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = c.BeginAttempt(ctx, "a", limit); !errors.Is(err, ErrAttemptBusy) {
				t.Fatalf("duplicate start=%v", err)
			}
			first, second := a.Activity("queue"), a.Activity("queue")
			now = now.Add(time.Second)
			first()
			first()
			model := a.Activity("model")
			now = now.Add(time.Second)
			second()
			if err = a.Heartbeat(ctx); err != nil {
				t.Fatal(err)
			}
			if a.Remaining() != limit-2*time.Second {
				t.Fatalf("elapsed attempt time was not subtracted: %v", a.Remaining())
			}
			if elapsed, _ := c.Elapsed(ctx, "a"); elapsed != 2*time.Second+timeLease {
				t.Fatalf("no ahead reservation: %v", elapsed)
			}
			now = now.Add(time.Second)
			model()
			if err = a.Finish(ctx); err != nil {
				t.Fatal(err)
			}
			clock, err := c.Timing(ctx, "a")
			if err != nil {
				t.Fatal(err)
			}
			if clock.Elapsed != 3*time.Second || clock.Unconfirmed != 0 || clock.Activities["queue"] != 2*time.Second || clock.Activities["model"] != 2*time.Second {
				t.Fatalf("timings=%+v", clock)
			}
			now = now.Add(10 * time.Hour)
			if err = a.Finish(ctx); err != nil {
				t.Fatal(err)
			}
			if durable {
				c, err = NewController(db)
				if err != nil {
					t.Fatal(err)
				}
				c.now = func() time.Time { return now }
			}
			a, err = c.BeginAttempt(ctx, "a", limit)
			if err != nil {
				t.Fatal(err)
			}
			if a.Remaining() != limit-3*time.Second {
				t.Fatalf("charged approval pause or reset role time: %v", a.Remaining())
			}
			now = now.Add(time.Second)
			if err = a.Finish(ctx); err != nil {
				t.Fatal(err)
			}
			if elapsed, _ := c.Elapsed(ctx, "a"); elapsed != 4*time.Second {
				t.Fatalf("elapsed=%v", elapsed)
			}
		})
	}
}

func TestUnlimitedRoleTimeSurvivesMultiDayWorkAndReconstruction(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "agents.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	now := time.Unix(100, 0)
	c, err := NewController(store.DB())
	if err != nil {
		t.Fatal(err)
	}
	c.now = func() time.Time { return now }
	if err = c.Register(ctx, invocation("multi-day"), 1, 1); err != nil {
		t.Fatal(err)
	}
	// Simulate settled work; do not sleep for three days or weaken lease fencing.
	if err = c.Charge(ctx, "multi-day", 72*time.Hour); err != nil {
		t.Fatal(err)
	}
	a, err := c.BeginAttempt(ctx, "multi-day", 0)
	if err != nil {
		t.Fatal("unlimited cumulative time rejected", err)
	}
	now = now.Add(2 * time.Second)
	if err = a.Heartbeat(ctx); err != nil {
		t.Fatal(err)
	}
	if err = a.Check(ctx); err != nil {
		t.Fatal(err)
	}
	if err = a.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	c, err = NewController(store.DB())
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(4 * 24 * time.Hour)
	c.now = func() time.Time { return now }
	if _, err = c.BeginAttempt(ctx, "multi-day", time.Hour); !errors.Is(err, ErrTimeLimit) {
		t.Fatal("explicit limit bypassed", err)
	}
	a, err = c.BeginAttempt(ctx, "multi-day", 0)
	if err != nil {
		t.Fatal("restart imposed deadline", err)
	}
	now = now.Add(timeLease + time.Second)
	if err = a.Check(ctx); !errors.Is(err, ErrAttemptConflict) {
		t.Fatal("unlimited time disabled lease fence", err)
	}
	next, err := c.BeginAttempt(ctx, "multi-day", 0)
	if err != nil {
		t.Fatal(err)
	}
	if err = a.Heartbeat(ctx); !errors.Is(err, ErrAttemptConflict) {
		t.Fatal("stale attempt renewed", err)
	}
	if err = next.Finish(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestControllerCrashRetainsReservedTimeAndFencesOldAttempt(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "agents.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Unix(100, 0)
	newController := func() *Controller {
		c, err := NewController(store.DB())
		if err != nil {
			t.Fatal(err)
		}
		c.now = func() time.Time { return now }
		return c
	}
	c := newController()
	ctx := context.Background()
	if err = c.Register(ctx, invocation("a"), 1, 1); err != nil {
		t.Fatal(err)
	}
	limit := 5 * timeLease
	old, err := c.BeginAttempt(ctx, "a", limit)
	if err != nil {
		t.Fatal(err)
	}
	endModel := old.Activity("model")
	now = now.Add(2 * time.Second)
	if err = old.Heartbeat(ctx); err != nil {
		t.Fatal(err)
	}
	c = newController()
	if _, err = c.BeginAttempt(ctx, "a", limit); !errors.Is(err, ErrAttemptBusy) {
		t.Fatalf("unexpired lease reused: %v", err)
	}
	now = now.Add(timeLease + time.Second)
	a, err := c.BeginAttempt(ctx, "a", limit)
	if err != nil {
		t.Fatal(err)
	}
	if a.Remaining() != limit-(2*time.Second+timeLease) {
		t.Fatalf("crash reset time: %v", a.Remaining())
	}
	endModel()
	for _, check := range []func(context.Context) error{old.Check, old.Heartbeat, old.Finish} {
		if err = check(ctx); !errors.Is(err, ErrAttemptConflict) {
			t.Fatalf("old attempt changed successor: %v", err)
		}
	}
	now = now.Add(time.Second)
	if err = a.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	clock, err := c.Timing(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	if clock.Elapsed != 3*time.Second+timeLease || clock.Unconfirmed != timeLease || clock.Activities["model"] != 2*time.Second {
		t.Fatalf("crash timing=%+v", clock)
	}
}

func TestControllerRepeatedCrashCannotResetTimeLimit(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "agents.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	now := time.Unix(100, 0)
	c, err := NewController(store.DB())
	if err != nil {
		t.Fatal(err)
	}
	c.now = func() time.Time { return now }
	if err = c.Register(ctx, invocation("a"), 1, 1); err != nil {
		t.Fatal(err)
	}
	limit := timeLease + timeLease/2
	for attempt := 0; attempt < 3; attempt++ {
		_, err = c.BeginAttempt(ctx, "a", limit)
		if attempt < 2 && err != nil {
			t.Fatal(err)
		}
		if attempt == 2 && !errors.Is(err, ErrTimeLimit) {
			t.Fatalf("crashes restored time budget: %v", err)
		}
		now = now.Add(timeLease + time.Second)
		c, err = NewController(store.DB())
		if err != nil {
			t.Fatal(err)
		}
		c.now = func() time.Time { return now }
	}
	if elapsed, err := c.Elapsed(ctx, "a"); err != nil || elapsed != limit {
		t.Fatalf("elapsed=%v error=%v", elapsed, err)
	}
}

func TestControllerTimeWriteFailureDoesNotPartiallyReserveOrRefund(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "agents.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	c, err := NewController(store.DB())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err = c.Register(ctx, invocation("a"), 1, 1); err != nil {
		t.Fatal(err)
	}
	fail := func() {
		if _, err = store.DB().Exec(`CREATE TRIGGER fail_agent_time BEFORE UPDATE OF elapsed_ns ON harness_agent_invocations BEGIN SELECT RAISE(ABORT,'fixture elapsed write failure'); END`); err != nil {
			t.Fatal(err)
		}
	}
	fail()
	_, err = c.BeginAttempt(ctx, "a", 30*time.Second)
	var persistence interface{ PersistenceFailure() bool }
	if !errors.As(err, &persistence) || !persistence.PersistenceFailure() {
		t.Fatalf("write failure not classified: %v", err)
	}
	if elapsed, _ := c.Elapsed(ctx, "a"); elapsed != 0 {
		t.Fatalf("partial reserve=%v", elapsed)
	}
	if _, err = store.DB().Exec(`DROP TRIGGER fail_agent_time`); err != nil {
		t.Fatal(err)
	}
	a, err := c.BeginAttempt(ctx, "a", 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	fail()
	if err = a.Finish(ctx); !errors.As(err, &persistence) {
		t.Fatalf("settlement failure not classified: %v", err)
	}
	if elapsed, _ := c.Elapsed(ctx, "a"); elapsed != timeLease {
		t.Fatalf("partial refund=%v", elapsed)
	}
}
