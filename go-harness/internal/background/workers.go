package background

import (
	"context"
	"errors"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	bt "github.com/omengye/deerflow-acp/go-harness/internal/task"
)

// StartWorkers starts bounded dispatch and outbox intake. Context cancellation
// stops dispatch only; DrainAndClose owns cancellation/drain of running tasks.
func (s *Service) StartWorkers(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return harness.ErrBackgroundClosed
	}
	if s.started {
		return errors.New("background: workers already started")
	}
	s.started = true
	dispatch, stop := context.WithCancel(ctx)
	s.dispatchCancel = stop
	for i := 0; i < s.config.MaxWorkers; i++ {
		s.workers.Add(1)
		go s.worker(context.WithoutCancel(ctx))
	}
	go func() { s.workers.Wait(); close(s.workersDone) }()
	go s.scan(dispatch)
	return nil
}

func (s *Service) scan(ctx context.Context) {
	defer close(s.scanDone)
	defer close(s.jobs)
	ticker := time.NewTicker(s.config.PollInterval)
	defer ticker.Stop()
	for {
		if err := s.applyStops(ctx, ""); err != nil && !errors.Is(err, context.Canceled) {
			s.report(err)
		}
		if err := s.wakeWaiting(ctx); err != nil && !errors.Is(err, context.Canceled) {
			s.report(err)
		}
		if err := s.dispatch(ctx); err != nil && !errors.Is(err, context.Canceled) {
			s.report(err)
		}
		if err := s.DeliverNotifications(ctx); err != nil && !errors.Is(err, context.Canceled) {
			s.report(err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-s.wakeup:
		}
	}
}

type wakeupContextKey struct{}

func (s *Service) wakeWaiting(ctx context.Context) error {
	if s.config.Waits == nil {
		return nil
	}
	wakeups, err := s.config.Waits.ReadyWakeups(ctx)
	var failures []error
	if err != nil {
		failures = append(failures, err)
	}
	for _, wakeup := range wakeups {
		s.mu.Lock()
		stopped := s.closed || s.draining
		s.mu.Unlock()
		if stopped {
			break
		}
		if wakeup.TaskID == "" || wakeup.Version < 1 || len(wakeup.Data) == 0 {
			failures = append(failures, harness.ErrInvalidInput)
			continue
		}
		_, err := s.tasks.Resume(context.WithValue(ctx, wakeupContextKey{}, wakeup), &bt.Resume{TaskID: wakeup.TaskID, ExpectedVersion: wakeup.Version, Data: wakeup.Data})
		if err != nil && !errors.Is(err, bt.ErrVersionConflict) && !errors.Is(err, bt.ErrIllegalTransition) && !errors.Is(err, bt.ErrAlreadyTerminal) {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (s *Service) dispatch(ctx context.Context) error {
	keys := s.keys
	if len(keys) == 0 {
		return nil
	}
	cursor := ""
	for {
		page, err := s.tasks.ListPending(ctx, &bt.Filter{ExecutorKeys: keys, Cursor: cursor, Limit: 100})
		if err != nil {
			return err
		}
		for _, task := range page.Tasks {
			binding, blocked, bindingErr := loadBinding(ctx, s.store.DB(), task.Spec.ID)
			if errors.Is(bindingErr, harness.ErrNotFound) {
				continue
			} else if bindingErr != nil {
				return bindingErr
			} else if blocked != "" {
				continue
			}
			if readiness, ok := s.config.Attempts.(ResourceReadiness); ok {
				if err := readiness.CheckResources(ctx, binding); err != nil {
					if errors.Is(err, harness.ErrResourcesWaiting) || errors.Is(err, harness.ErrResourcesIncompatible) {
						continue
					}
					return err
				}
			}
			s.mu.Lock()
			if s.closed || s.draining {
				s.mu.Unlock()
				return nil
			}
			if s.inflight[task.Spec.ID] || s.backoff[task.Spec.ID].After(time.Now()) {
				s.mu.Unlock()
				continue
			}
			s.inflight[task.Spec.ID] = true
			s.mu.Unlock()
			select {
			case s.jobs <- task.Spec.ID:
			case <-ctx.Done():
				s.mu.Lock()
				delete(s.inflight, task.Spec.ID)
				s.mu.Unlock()
				return ctx.Err()
			default:
				// A full queue must not starve outbox intake while workers
				// are blocked in long executions. The next scan retries it.
				s.mu.Lock()
				delete(s.inflight, task.Spec.ID)
				s.mu.Unlock()
				return nil
			}
		}
		if page.NextCursor == "" {
			return nil
		}
		cursor = page.NextCursor
	}
}

func (s *Service) worker(ctx context.Context) {
	defer s.workers.Done()
	for id := range s.jobs {
		s.mu.Lock()
		closed := s.closed || s.draining
		if !closed {
			s.running++
		}
		s.mu.Unlock()
		var err error
		if !closed {
			err = s.executeAdmitted(ctx, id)
		}
		s.mu.Lock()
		if !closed {
			s.running--
		}
		delete(s.inflight, id)
		if err != nil {
			s.backoff[id] = time.Now().Add(max(s.config.PollInterval, 250*time.Millisecond))
		} else {
			delete(s.backoff, id)
		}
		for taskID, until := range s.backoff {
			if until.Before(time.Now()) {
				delete(s.backoff, taskID)
			}
		}
		// Joined execution can still have an uncommitted terminal transaction.
		// Keep its diagnostic, checkpoint and ledger state until a successful
		// transition, or evict once the lease is definitively lost or terminal.
		if err == nil || errors.Is(err, bt.ErrLeaseLost) || errors.Is(err, bt.ErrAlreadyTerminal) || errors.Is(err, bt.ErrVersionConflict) {
			for key, state := range s.attempts {
				if state.scope.Binding.TaskID == id && state.isJoined() {
					delete(s.attempts, key)
				}
			}
		}
		s.mu.Unlock()
		if err != nil && !errors.Is(err, harness.ErrResourcesWaiting) && !errors.Is(err, harness.ErrResourcesIncompatible) && !errors.Is(err, harness.ErrChildSessionBusy) && !errors.Is(err, bt.ErrVersionConflict) && !errors.Is(err, bt.ErrIllegalTransition) {
			s.report(err)
		}
		s.wake()
	}
}

type resourceAdmissionKey struct{}

func (s *Service) executeAdmitted(ctx context.Context, id string) error {
	if admission, ok := s.config.Attempts.(ResourceAdmission); ok {
		admitted, release, finish, err := admission.BeginResourceAttempt(ctx, id)
		if err != nil {
			return err
		}
		defer release()
		defer finish()
		ctx = context.WithValue(admitted, resourceAdmissionKey{}, release)
	}
	return s.executeTask(ctx, id)
}

// DrainAndClose returns nil only after the dispatcher, native executions and
// their injected cleanup have returned. It never closes the shared database.
// A deadline error leaves the service closed to submissions; callers may wait
// again, and must retain database/resources while executions are still alive.
func (s *Service) DrainAndClose(ctx context.Context) error {
	if _, ok := ctx.Deadline(); !ok {
		return bt.ErrCloseDeadlineRequired
	}
	s.mu.Lock()
	s.closed = true
	started := s.started
	stop := s.dispatchCancel
	s.mu.Unlock()
	if stop != nil {
		stop()
	}
	if started {
		select {
		case <-s.scanDone:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	err := s.drainClaims(ctx)
	if started {
		select {
		case <-s.workersDone:
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		}
	}
	s.mu.Lock()
	cleanupErr := s.cleanupErr
	s.mu.Unlock()
	if cleanupErr != nil {
		err = errors.Join(err, harness.ErrBackgroundUncertain, cleanupErr)
	}
	return err
}
