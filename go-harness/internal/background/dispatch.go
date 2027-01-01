package background

import (
	"context"
	"crypto/rand"
	"errors"
	"strings"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	bt "github.com/omengye/deerflow-acp/go-harness/internal/task"
)

// Handler runs an explicitly installed host job inside the same ownership,
// budget and cleanup gates as a durable agent.
type Handler interface {
	Key() string
	LeaseExpiryPolicy() bt.LeaseExpiryPolicy
	Execute(context.Context, *bt.Task, *workerIO) (*outcome, error)
}

type outcome struct {
	Status           bt.Status
	Data, Checkpoint []byte
	Error            string
}

type workerIO struct {
	controls chan bt.ControlRequest
	emit     func(context.Context, string, []byte) (*bt.ProgressReceipt, error)
}

func (r *workerIO) Controls() <-chan bt.ControlRequest { return r.controls }

// A claim lives until the final transaction returns. Only SQLite can grant
// ownership. Local bookkeeping routes controls and lets shutdown join workers.
type claim struct {
	workerIO
	done chan struct{}
	err  error
	sent map[bt.ControlKind]bool // protected by Service.mu
}

func (c *claim) signal(kind bt.ControlKind, reason string) {
	if c != nil && !c.sent[kind] {
		c.sent[kind] = true
		c.controls <- bt.ControlRequest{Kind: kind, Reason: reason}
	}
}

func (s *Service) submitTask(ctx context.Context, spec bt.Spec) (*bt.Task, error) {
	policy := bt.LeaseExpiryRetry
	if spec.ExecutorKey == subagentKey {
		if _, ok := ctx.Value(nativeContextKey{}).(*nativeSubmission); !ok {
			return nil, harness.ErrPermissionDenied
		}
	} else if h := s.handlers[spec.ExecutorKey]; h != nil {
		policy = h.LeaseExpiryPolicy()
	} else {
		return nil, harness.ErrBackgroundUnavailable
	}
	task, err := s.tasks.Create(ctx, &bt.Create{Spec: spec, LeaseExpiryPolicy: policy})
	if err != nil {
		return nil, err
	}
	return task, s.sendCreated(ctx, task)
}

func (s *Service) requestCancel(ctx context.Context, id, reason string) error {
	var previous int64
	for {
		t, err := s.tasks.Get(ctx, id)
		if err != nil {
			return err
		}
		if t.CancelRequestedAt == nil {
			if t.Version == previous {
				return bt.ErrVersionConflict
			}
			previous = t.Version
			t, err = s.tasks.RequestCancel(ctx, &bt.Cancellation{TaskID: id, ExpectedVersion: t.Version, Reason: reason})
			if errors.Is(err, bt.ErrVersionConflict) {
				continue
			}
			if err != nil {
				return err
			}
		}
		s.mu.Lock()
		s.active[id].signal(bt.ControlStop, t.CancelReason)
		s.mu.Unlock()
		return nil
	}
}

func (s *Service) drainClaims(ctx context.Context) error {
	s.mu.Lock()
	wait := make([]*claim, 0, len(s.active))
	for _, c := range s.active {
		c.signal(bt.ControlDrain, "harness shutdown")
		wait = append(wait, c)
	}
	s.mu.Unlock()
	var err error
	for _, c := range wait {
		select {
		case <-c.done:
			err = errors.Join(err, c.err)
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		}
	}
	return err
}

func (s *Service) executeTask(ctx context.Context, id string) (retErr error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return harness.ErrBackgroundClosed
	}
	if s.active[id] != nil {
		s.mu.Unlock()
		return bt.ErrVersionConflict
	}
	c := &claim{done: make(chan struct{}), sent: make(map[bt.ControlKind]bool)}
	c.controls = make(chan bt.ControlRequest, 2) // at most one drain and one stop
	s.active[id] = c
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.active, id)
		c.err = retErr
		close(c.done)
		s.mu.Unlock()
	}()

	pending, err := s.tasks.Get(ctx, id)
	if err != nil {
		return err
	}
	e := managedExecutor{service: s, inner: s.handlers[pending.Spec.ExecutorKey]}
	if err = e.ValidateExecution(ctx, pending); err != nil {
		return err
	}
	started, err := s.tasks.Start(ctx, &bt.Revision{TaskID: id, ExpectedVersion: pending.Version})
	if err != nil {
		return err
	}
	c.emit = func(ctx context.Context, eventID string, data []byte) (*bt.ProgressReceipt, error) {
		if eventID == "" {
			eventID = rand.Text()
		}
		return s.tasks.AppendTaskEvent(ctx, &bt.ProgressWrite{TaskID: id, Attempt: started.Attempt, EventID: eventID, Data: data})
	}

	// The heartbeat continues during cleanup even if the work context has
	// been canceled. Join it before publishing a checkpoint or final result.
	work, cancel := context.WithCancel(ctx)
	defer cancel()
	final := context.WithoutCancel(ctx)
	stop := make(chan struct{})
	joined := make(chan error, 1)
	go func() {
		err := s.renew(final, started, c, stop)
		if err != nil {
			cancel()
		}
		joined <- err
	}()
	result, runErr := e.Execute(work, started, &c.workerIO)
	close(stop)
	if err = <-joined; err != nil {
		return errors.Join(err, runErr)
	}
	return s.finish(final, started, result, runErr)
}

func (s *Service) renew(ctx context.Context, t *bt.Task, c *claim, stop <-chan struct{}) error {
	ticker := time.NewTicker(s.config.HeartbeatInterval)
	defer ticker.Stop()
	for {
		if t.CancelRequestedAt != nil {
			s.mu.Lock()
			c.signal(bt.ControlStop, t.CancelReason)
			s.mu.Unlock()
			return nil
		}
		select {
		case <-stop:
			return nil
		case <-ticker.C:
			next, err := s.tasks.Heartbeat(ctx, &bt.Revision{TaskID: t.Spec.ID, ExpectedVersion: t.Version})
			if errors.Is(err, bt.ErrVersionConflict) {
				next, err = s.currentAttempt(ctx, t)
			}
			if err != nil {
				return err
			}
			t = next
		}
	}
}

func (s *Service) currentAttempt(ctx context.Context, started *bt.Task) (*bt.Task, error) {
	current, err := s.tasks.Get(ctx, started.Spec.ID)
	if err != nil {
		return nil, err
	}
	if current.Status != bt.StatusRunning || current.Attempt != started.Attempt {
		return nil, bt.ErrLeaseLost
	}
	return current, nil
}

func boundedFailure(msg string) string {
	if msg == "" {
		return bt.ErrInvalidExecutionResult.Error()
	}
	return strings.ToValidUTF8(msg[:min(len(msg), 4096)], "")
}

func (s *Service) finish(ctx context.Context, started *bt.Task, result *outcome, runErr error) error {
	if runErr != nil {
		result = &outcome{Status: bt.StatusFailed, Error: runErr.Error()}
	}
	if result == nil {
		result = &outcome{Status: bt.StatusFailed, Error: bt.ErrInvalidExecutionResult.Error()}
	}
	id := started.Spec.ID
	var previous int64
	for {
		t, err := s.currentAttempt(ctx, started)
		if err != nil {
			return err
		}
		if previous != 0 && (t.Version == previous || t.CancelRequestedAt == nil) {
			return bt.ErrVersionConflict
		}
		previous = t.Version
		switch {
		case t.CancelRequestedAt != nil || result.Status == bt.StatusCanceled:
			reason := t.CancelReason
			if reason == "" && result.Status == bt.StatusCanceled {
				reason = result.Error
			}
			_, err = s.tasks.AckCancel(ctx, &bt.Cancellation{TaskID: id, ExpectedVersion: t.Version, Reason: reason})
		case result.Status == bt.StatusFailed:
			_, err = s.tasks.Fail(ctx, &bt.Failure{TaskID: id, ExpectedVersion: t.Version, Error: boundedFailure(result.Error)})
		case result.Status == bt.StatusCompleted:
			_, err = s.tasks.Complete(ctx, &bt.Completion{TaskID: id, ExpectedVersion: t.Version, Data: result.Data})
		case result.Status == bt.StatusWaitingInput:
			_, err = s.tasks.WaitInput(ctx, &bt.Checkpoint{TaskID: id, ExpectedVersion: t.Version, Checkpoint: result.Checkpoint})
		case result.Status == bt.StatusSuspended:
			_, err = s.tasks.Suspend(ctx, &bt.Checkpoint{TaskID: id, ExpectedVersion: t.Version, Checkpoint: result.Checkpoint})
		default:
			return bt.ErrInvalidExecutionResult
		}
		// Cancellation can advance the version after the read. Recheck
		// ownership and stop intent, never execute the job again.
		if !errors.Is(err, bt.ErrVersionConflict) {
			return err
		}
	}
}
