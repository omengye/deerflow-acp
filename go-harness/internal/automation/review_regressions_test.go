package automation

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// A task with an unreadable definition is listed with minimal fields and can
// be deleted with its column revision; it never hides other tasks.
func TestScheduleCorruptSpecIsListedAndDeletable(t *testing.T) {
	ctx := context.Background()
	s := fixture(t, func(context.Context, Spec, func(string) error) (Outcome, error) {
		return Outcome{Status: "completed"}, nil
	})
	broken := mustCreate(t, s, Spec{Name: "broken", Kind: "interval", EverySeconds: 60})
	healthy := mustCreate(t, s, Spec{Name: "healthy", Kind: "interval", EverySeconds: 60})
	if _, err := s.db.ExecContext(ctx, `UPDATE harness_schedules SET spec='not json' WHERE id=?`, broken.Spec.ID); err != nil {
		t.Fatal(err)
	}
	for _, phase := range []string{"before quarantine", "after quarantine"} {
		items, err := s.List(ctx)
		if err != nil || len(items) != 2 {
			t.Fatal(phase, "list hid tasks", items, err)
		}
		var bad Schedule
		for _, item := range items {
			if item.Spec.ID == broken.Spec.ID {
				bad = item
			} else if item.Invalid || item.Spec.Name != "healthy" {
				t.Fatal(phase, "healthy task damaged", item)
			}
		}
		if !bad.Invalid || bad.PauseReason != "invalid_spec" || bad.Revision < 1 || bad.Spec.Workspace != "" || bad.Spec.Source != nil {
			t.Fatal(phase, "corrupt task not reported minimally", bad)
		}
		if phase == "before quarantine" {
			if _, err = s.db.ExecContext(ctx, `UPDATE harness_schedules SET next_ms=?`, time.Now().UnixMilli()-1000); err != nil {
				t.Fatal(err)
			}
			if err = s.Tick(ctx, time.Now()); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := s.Get(ctx, broken.Spec.ID); !errors.Is(err, ErrCorrupt) {
		t.Fatal("corrupt task readable as a full definition", err)
	}
	current, _ := s.Get(ctx, broken.Spec.ID)
	if _, err := s.RunNow(ctx, broken.Spec.ID, current.Revision); !errors.Is(err, ErrInvalid) {
		t.Fatal("corrupt task accepted a run request", err)
	}
	if err := s.SetPaused(ctx, broken.Spec.ID, false, current.Revision); !errors.Is(err, ErrInvalid) {
		t.Fatal("corrupt task resumed", err)
	}
	if err := s.Delete(ctx, broken.Spec.ID, current.Revision+1); !errors.Is(err, ErrConflict) {
		t.Fatal("stale revision deleted a corrupt task", err)
	}
	// The running check still applies to a corrupt definition.
	if _, err := s.db.ExecContext(ctx, `INSERT INTO harness_schedule_occurrences(id,schedule_id,due_ms,status) VALUES('active',?,1,'running')`, broken.Spec.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, broken.Spec.ID, current.Revision); !errors.Is(err, ErrBusy) {
		t.Fatal("running corrupt task deleted", err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE harness_schedule_occurrences SET status='unknown' WHERE id='active'`); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, broken.Spec.ID, current.Revision); err != nil {
		t.Fatal("corrupt task could not be deleted", err)
	}
	items, err := s.List(ctx)
	if err != nil || len(items) != 1 || items[0].Spec.ID != healthy.Spec.ID {
		t.Fatal(items, err)
	}
}

// A manual request that coincides with a due occurrence survives it: both
// run, one after the other, and the manual run leaves the calendar alone.
func TestScheduleRunNowCoincidingWithDueKeepsBothTriggers(t *testing.T) {
	for name, delay := range map[string]time.Duration{"same millisecond": 0, "after due": 30 * time.Second} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			var mu sync.Mutex
			running := 0
			s := fixture(t, func(context.Context, Spec, func(string) error) (Outcome, error) {
				mu.Lock()
				running++
				overlap := running > 1
				mu.Unlock()
				time.Sleep(10 * time.Millisecond)
				mu.Lock()
				running--
				mu.Unlock()
				if overlap {
					return Outcome{}, errors.New("manual and scheduled runs overlapped")
				}
				return Outcome{Status: "completed"}, nil
			})
			v := mustCreate(t, s, Spec{Name: "both", Kind: "interval", EverySeconds: 60})
			v, err := s.RunNow(ctx, v.Spec.ID, v.Revision)
			if err != nil || !v.RunRequested {
				t.Fatal(v, err)
			}
			due := v.Next
			if err = s.Tick(ctx, due.Add(delay)); err != nil {
				t.Fatal(err)
			}
			h, err := s.History(ctx, v.Spec.ID)
			if err != nil || len(h) != 2 {
				t.Fatal("a trigger was lost", h, err)
			}
			triggers := map[string]int{}
			for _, o := range h {
				triggers[o.Trigger]++
				if o.Outcome.Status != "completed" {
					t.Fatal(o)
				}
			}
			if triggers[""] != 1 || triggers["manual"] != 1 {
				t.Fatal(triggers)
			}
			got := currentSchedule(t, s, v.Spec.ID)
			if got.RunRequested || got.Paused || got.Failures != 0 || !got.Next.Equal(due.Add(time.Minute)) {
				t.Fatal("manual run changed the calendar or lost its request state", got)
			}
		})
	}
}

func TestScheduleDeferredManualGetsNextTurnEvenAfterRestart(t *testing.T) {
	for _, elapsed := range []time.Duration{time.Minute, 61 * time.Second} {
		t.Run(elapsed.String(), func(t *testing.T) {
			ctx := t.Context()
			s := fixture(t, func(context.Context, Spec, func(string) error) (Outcome, error) {
				return Outcome{Status: "completed"}, nil
			})
			v := mustCreate(t, s, Spec{Name: "slow", Kind: "interval", EverySeconds: 60})
			v, err := s.RunNow(ctx, v.Spec.ID, v.Revision)
			if err != nil {
				t.Fatal(err)
			}
			run := func(now time.Time, manual bool) {
				t.Helper()
				c, _, err := s.claim(ctx, now)
				if err != nil || c == nil || c.manual != manual {
					t.Fatalf("want manual=%v, got %+v, err=%v", manual, c, err)
				}
				if err := s.execute(ctx, c); err != nil {
					t.Fatal(err)
				}
			}
			run(v.Next, false)
			// The worker becomes available only after the next calendar fire
			// is due. Reopen to prove priority survives a daemon restart.
			s, err = New(ctx, s.db, s.run)
			if err != nil {
				t.Fatal(err)
			}
			before := currentSchedule(t, s, v.Spec.ID)
			if !before.RunRequested || !before.Next.Equal(v.Next.Add(time.Minute)) {
				t.Fatal("lost pending manual request or calendar", before)
			}
			run(v.Next.Add(elapsed), true)
			after := currentSchedule(t, s, v.Spec.ID)
			if after.RunRequested || !after.Next.Equal(before.Next) || after.Failures != 0 || after.Paused {
				t.Fatal("manual turn changed the calendar", after)
			}
			run(v.Next.Add(elapsed), false)
			if got := currentSchedule(t, s, v.Spec.ID); !got.Next.Equal(v.Next.Add(2 * time.Minute)) {
				t.Fatal("missed the next scheduled fire", got)
			}
		})
	}
}

// Work queued behind a busy workspace must not hold worker slots: another
// workspace's due task starts on the production dispatch path.
func TestScheduleDispatchSkipsBusyWorkspace(t *testing.T) {
	ctx := context.Background()
	release := make(chan struct{})
	started := make(chan string, 8)
	s := fixture(t, func(_ context.Context, spec Spec, _ func(string) error) (Outcome, error) {
		started <- spec.Name
		if spec.Workspace != "" && spec.Name != "b" {
			<-release
		}
		return Outcome{Status: "completed"}, nil
	})
	shared := t.TempDir()
	order := []string{"a1", "a2", "a3", "b"}
	ids := map[string]string{}
	for _, name := range order {
		spec := Spec{Name: name, Kind: "interval", EverySeconds: 60}
		if name != "b" {
			spec.Workspace = shared
		}
		ids[name] = mustCreate(t, s, spec).Spec.ID
	}
	now := time.Now()
	for i, name := range order {
		if _, err := s.db.ExecContext(ctx, `UPDATE harness_schedules SET next_ms=? WHERE id=?`, now.UnixMilli()-int64(len(order)-i)*1000, ids[name]); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := s.dispatch(ctx, now); err != nil {
			t.Fatal(err)
		}
	}
	got := map[string]bool{}
	for len(got) < 2 {
		select {
		case name := <-started:
			got[name] = true
		case <-time.After(5 * time.Second):
			t.Fatal("other workspace starved", got)
		}
	}
	if !got["a1"] || !got["b"] {
		t.Fatal("wrong tasks started", got)
	}
	if n := len(s.slots); n > 2 {
		t.Fatal("queued same-workspace work holds slots", n)
	}
	select {
	case name := <-started:
		t.Fatal("same-workspace task overlapped", name)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	// Freed workspace work is claimed by later dispatch passes.
	deadline := time.Now().Add(5 * time.Second)
	for len(got) < len(order) && time.Now().Before(deadline) {
		if err := s.dispatch(ctx, now); err != nil {
			t.Fatal(err)
		}
		select {
		case name := <-started:
			got[name] = true
		case <-time.After(20 * time.Millisecond):
		}
	}
	s.workers.Wait()
	if len(got) != len(order) {
		t.Fatal("queued work never ran", got)
	}
}

// Request tombstones age from deletion, so a replay just after deleting an
// old task cannot recreate it.
func TestScheduleDeletedRequestTombstoneAgesFromDeletion(t *testing.T) {
	ctx := context.Background()
	s := fixture(t, nil)
	spec := Spec{Name: "idempotent", Workspace: t.TempDir(), Prompt: "task", Kind: "interval", EverySeconds: 60}
	v, err := s.CreateIdempotent(ctx, spec, "request")
	if err != nil {
		t.Fatal(err)
	}
	// The task was created long before it is deleted.
	if _, err = s.db.ExecContext(ctx, `UPDATE harness_schedule_requests SET created_ms=?`, time.Now().Add(-31*24*time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err = s.Delete(ctx, v.Spec.ID, v.Revision); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for _, at := range []time.Time{now, now.Add(requestTombstoneRetention - time.Hour)} {
		if err = s.Prune(ctx, at); err != nil {
			t.Fatal(err)
		}
		if replay, err := s.CreateIdempotent(ctx, spec, "request"); !errors.Is(err, ErrNotFound) {
			t.Fatal("replay recreated a deleted task inside retention", at.Sub(now), replay, err)
		}
	}
	if err = s.Prune(ctx, now.Add(requestTombstoneRetention+time.Hour)); err != nil {
		t.Fatal(err)
	}
	replay, err := s.CreateIdempotent(ctx, spec, "request")
	if err != nil || replay.Spec.ID == v.Spec.ID {
		t.Fatal("expired tombstone still blocks the request", replay, err)
	}
}
