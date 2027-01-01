package background

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	bt "github.com/omengye/deerflow-acp/go-harness/internal/task"
)

func TestHostClaimAndRemoteStop(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	started, done := make(chan struct{}), make(chan error, 1)
	var calls atomic.Int32
	s, _ := newFixture(t, func(c *Config) {
		c.AdditionalExecutors = []Handler{&fixtureExecutor{run: func(ctx context.Context, task *bt.Task, io *workerIO) (*outcome, error) {
			if calls.Add(1) != 1 {
				return nil, errors.New("second execution")
			}
			close(started)
			select {
			case msg := <-io.controls:
				if msg.Kind != bt.ControlStop || msg.Reason != "remote stop" {
					return nil, errors.New("incorrect cancellation")
				}
				// A late model result cannot override durable cancellation.
				return &outcome{Status: bt.StatusCompleted, Data: []byte("late")}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}}}
	})
	remote, err := New(ctx, s.config)
	if err != nil {
		t.Fatal(err)
	}
	task := submitFixture(t, s, submission("parent", "remote"))
	go func() { done <- s.executeTask(ctx, task.ID) }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	for _, other := range []*Service{s, remote} {
		err = other.executeTask(ctx, task.ID)
		if !errors.Is(err, bt.ErrVersionConflict) && !errors.Is(err, bt.ErrIllegalTransition) {
			t.Fatalf("duplicate claim: %v", err)
		}
	}
	if _, err = remote.Cancel(ctx, actor("parent"), task.ID, "remote stop"); err != nil {
		t.Fatal(err)
	}
	select {
	case err = <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	final, err := s.tasks.Get(ctx, task.ID)
	if err != nil || final.Status != bt.StatusCanceled || final.ResultError != "remote stop" || len(final.ResultData) > 0 || final.Attempt != 1 || calls.Load() != 1 {
		t.Fatalf("lost cancellation or repeated side effect: %+v calls=%d err=%v", final, calls.Load(), err)
	}
}

func TestHostRejectsCorruptSpecBeforeClaim(t *testing.T) {
	s, _ := newFixture(t, nil)
	task := submitFixture(t, s, submission("parent", "corrupt"))
	row, err := s.tasks.Get(t.Context(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	row.Spec.Payload = []byte("other")
	data, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.store.DB().Exec("UPDATE eino_background_tasks SET payload=? WHERE id=?", data, task.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.executeTask(t.Context(), task.ID); !errors.Is(err, harness.ErrTaskOriginConflict) {
		t.Fatalf("unbound payload: %v", err)
	}
	got, err := s.tasks.Get(t.Context(), task.ID)
	if err != nil || got.Status != bt.StatusPending || got.Attempt != 0 {
		t.Fatalf("corrupt claim: %+v %v", got, err)
	}
}

func TestHostCommitConflictIsNotRetriedAsCancellation(t *testing.T) {
	var committed atomic.Int32
	s, _ := newFixture(t, func(c *Config) {
		c.OnTransitionTx = func(_ context.Context, _ *sql.Tx, _ TaskScope, _, after *bt.Task) error {
			if after.Status == bt.StatusCompleted && committed.Add(1) == 1 {
				return bt.ErrVersionConflict
			}
			return nil
		}
	})
	task := submitFixture(t, s, submission("parent", "rollback"))
	if err := s.executeTask(t.Context(), task.ID); !errors.Is(err, bt.ErrVersionConflict) {
		t.Fatalf("commit failure not propagated: %v", err)
	}
	stored, err := s.tasks.Get(t.Context(), task.ID)
	if err != nil || stored.Status != bt.StatusRunning || committed.Load() != 1 || countRows(t, s.store, "harness_background_child_leases") != 1 {
		t.Fatalf("failed transition retried or lease released: %+v %v", stored, err)
	}
}
