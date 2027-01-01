package background

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/eino/adk"
	bt "github.com/cloudwego/eino/adk/backgroundtask"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func submitADKFixture(t *testing.T, s *Service) string {
	t.Helper()
	input := &adk.AgentInput{Messages: []*schema.Message{schema.UserMessage("work")}}
	task, err := s.SubmitNativeSubagent(t.Context(), actor("parent"), submission("parent", "adk").Binding, input, "adk fixture")
	if err != nil {
		t.Fatal(err)
	}
	return task.ID
}

func TestADKCheckpointApprovalAndCompletion(t *testing.T) {
	ctx := t.Context()
	if err := StageADKCheckpoint(ctx, []byte("forged"), []string{"target"}); !errors.Is(err, harness.ErrPermissionDenied) {
		t.Fatalf("unowned checkpoint: %v", err)
	}
	var current *Service
	var joined atomic.Int32
	var target atomic.Value
	target.Store("approval-target")
	var late context.Context
	factory := &fixtureFactory{open: func(_ context.Context, scope TaskScope) (*Attempt, error) {
		return &Attempt{
			RunADK: func(work context.Context) (string, error) {
				switch scope.Attempt {
				case 1:
					late = context.WithoutCancel(work)
					if !errors.Is(StageADKCheckpoint(work, []byte("bad"), []string{"x", "x"}), harness.ErrCheckpointInvalid) {
						return "", errors.New("duplicate interrupt targets allowed")
					}
					data, ids := []byte("opaque"), []string{"approval-target"}
					err := StageADKCheckpoint(work, data, ids)
					data[0] = 'x'
					ids[0] = "forged"
					return "", err
				case 2:
					data, ok, err := current.CheckpointsForAttempt().Get(work, scope.Binding.TaskID+"/checkpoint")
					if err != nil || !ok || string(data) != "opaque" {
						return "", errors.New("lost checkpoint")
					}
					return "worker result", StageADKCheckpoint(work, nil, nil)
				}
				return "", errors.New("unexpected replay")
			},
			JoinAndClose: func(context.Context) error {
				joined.Add(1)
				if scope.Attempt == 1 && late != nil {
					if err := StageADKCheckpoint(late, []byte("late write"), []string{"forged"}); err == nil {
						return errors.New("checkpoint overwritten between address selection and commit")
					}
				}
				return nil
			},
		}, nil
	}}
	current, _ = newFixture(t, func(c *Config) {
		c.AgentNames = []string{"fixture-v1"}
		c.Attempts = factory
		c.Approvals = &fixtureBroker{target: &target}
	})
	if _, err := current.store.DB().Exec("CREATE TABLE fixture_approvals(task_id TEXT PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	id := submitADKFixture(t, current)
	if err := current.manager.Execute(ctx, id); err != nil {
		t.Fatal(err)
	}
	wait, err := current.tasks.Get(ctx, id)
	if err != nil || wait.Status != bt.StatusWaitingInput || joined.Load() != 1 {
		t.Fatalf("wait=%+v joined=%d err=%v", wait, joined.Load(), err)
	}
	var addr adkAddress
	if json.Unmarshal(wait.Checkpoint, &addr) != nil || addr.Sequence != 1 || !slices.Equal(addr.Targets, []string{"approval-target"}) {
		t.Fatalf("address=%s", wait.Checkpoint)
	}
	if err := StageADKCheckpoint(late, nil, nil); err == nil {
		t.Fatal("late write escaped attempt fence")
	}
	current, err = New(ctx, current.config)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := current.DrainAndClose(cleanup); err != nil {
			t.Error(err)
		}
	}()
	decision := harness.TaskApproval{ID: "approval", TaskVersion: wait.Version}
	if _, err = current.ResolveApproval(ctx, actor("parent"), id, decision); err != nil {
		t.Fatal(err)
	}
	if _, err = current.ResolveApproval(ctx, actor("parent"), id, decision); !errors.Is(err, bt.ErrVersionConflict) {
		t.Fatal("replayed grant", err)
	}
	if err = current.manager.Execute(ctx, id); err != nil {
		t.Fatal(err)
	}
	done, err := current.tasks.Get(ctx, id)
	if err != nil || done.Status != bt.StatusCompleted || string(done.ResultData) != "worker result" || joined.Load() != 2 {
		t.Fatalf("done=%+v joined=%d err=%v", done, joined.Load(), err)
	}
	if _, exists, err := current.store.Get(ctx, id+"/checkpoint"); err != nil || exists {
		t.Fatalf("stale checkpoint: %v %v", exists, err)
	}
}

func TestADKManagerControls(t *testing.T) {
	for _, tc := range []struct {
		name       string
		kind       bt.ControlKind
		want       bt.Status
		checkpoint bool
	}{
		{"stop", bt.ControlStop, bt.StatusCanceled, false},
		{"timeout", bt.ControlTimeout, bt.StatusFailed, false},
		{"drain", bt.ControlDrain, bt.StatusSuspended, true},
		{"unsafe_drain", bt.ControlDrain, bt.StatusFailed, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			controls := make(chan bt.ControlRequest, 1)
			observed := make(chan bt.ControlRequest, 1)
			started := make(chan struct{})
			var joined atomic.Bool
			factory := &fixtureFactory{open: func(context.Context, TaskScope) (*Attempt, error) {
				return &Attempt{HostControls: controls, ObserveControl: func(r bt.ControlRequest) { observed <- r },
					RunADK: func(work context.Context) (string, error) {
						close(started)
						<-work.Done()
						if tc.checkpoint {
							if err := StageADKCheckpoint(context.WithoutCancel(work), []byte("safe point"), nil); err != nil {
								return "", err
							}
						}
						return "", work.Err()
					}, JoinAndClose: func(context.Context) error { joined.Store(true); return nil },
				}, nil
			}}
			s, _ := newFixture(t, func(c *Config) { c.AgentNames = []string{"fixture-v1"}; c.Attempts = factory })
			id := submitADKFixture(t, s)
			done := make(chan error, 1)
			go func() { done <- s.manager.Execute(ctx, id) }()
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if tc.kind == bt.ControlStop {
				if _, err := s.Cancel(ctx, actor("parent"), id, "test control"); err != nil {
					t.Fatal(err)
				}
			} else {
				controls <- bt.ControlRequest{Kind: tc.kind, Reason: "test control"}
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			got, err := s.tasks.Get(ctx, id)
			if err != nil || got.Status != tc.want || !joined.Load() || len(observed) != 1 || (<-observed).Kind != tc.kind {
				t.Fatalf("got=%+v joined=%t err=%v", got, joined.Load(), err)
			}
			if tc.checkpoint {
				if data, ok, err := s.store.Get(ctx, id+"/checkpoint"); err != nil || !ok || string(data) != "safe point" {
					t.Fatal("unsafe suspension", err)
				}
			} else if tc.kind == bt.ControlDrain && got.ResultError != bt.ErrDrainCheckpointUnavailable.Error() {
				t.Fatalf("drain: %q", got.ResultError)
			}
		})
	}
}

func TestADKCheckpointRejectsUnboundResume(t *testing.T) {
	task := &bt.Task{Attempt: 2, Checkpoint: []byte(`{"target_ids":["expected"],"sequence":4}`), PendingResume: []byte(`{"other":true}`)}
	if _, err := nextADKSequence(task); !errors.Is(err, harness.ErrCheckpointInvalid) {
		t.Fatal(err)
	}
	task.PendingResume = []byte(`{"expected":false}`)
	if seq, err := nextADKSequence(task); seq != 5 || err != nil {
		t.Fatalf("next=%d %v", seq, err)
	}
}

func TestADKRejectsInvalidAttemptOrRevokedLeaseBeforeWork(t *testing.T) {
	for _, mode := range []string{"revoked", "ambiguous", "not_subagent"} {
		t.Run(mode, func(t *testing.T) {
			var called, joined atomic.Bool
			factory := &fixtureFactory{open: func(context.Context, TaskScope) (*Attempt, error) {
				a := &Attempt{RunADK: func(context.Context) (string, error) { called.Store(true); return "unexpected", nil }, JoinAndClose: func(context.Context) error { joined.Store(true); return nil }}
				switch mode {
				case "ambiguous":
					a.Agent = &fixtureNativeAgent{name: "fixture-v1"}
				case "revoked":
					host := make(chan bt.ControlRequest, 1)
					host <- bt.ControlRequest{Kind: bt.ControlDrain, Reason: "revoked"}
					a.HostControls = host
				}
				return a, nil
			}}
			s, _ := newFixture(t, func(c *Config) { c.AgentNames = []string{"fixture-v1"}; c.Attempts = factory })
			var id string
			if mode == "not_subagent" {
				id = submitFixture(t, s, submission("parent", "not-subagent")).ID
			} else {
				id = submitADKFixture(t, s)
			}
			if err := s.manager.Execute(t.Context(), id); err != nil {
				t.Fatal(err)
			}
			task, err := s.tasks.Get(t.Context(), id)
			if err != nil || task.Status != bt.StatusFailed || called.Load() || !joined.Load() {
				t.Fatalf("task=%+v called=%t joined=%t err=%v", task, called.Load(), joined.Load(), err)
			}
		})
	}
}
