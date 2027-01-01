package host

import (
	"context"
	"errors"
	"sync"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

// runIO joins outstanding auxiliary model calls before releasing run resources.
type runIO struct {
	mu     sync.Mutex
	closed bool
	parent context.Context
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	err    error
}

func newRunIO(ctx context.Context) *runIO {
	ioCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	return &runIO{ctx: ioCtx, parent: ctx, cancel: cancel}
}

func (r *runIO) begin(ctx context.Context) (context.Context, func(), error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, nil, context.Canceled
	}
	// The native cancel monitor may not have run yet. Do not admit a fresh
	// continuation (or tool) after the owning caller has already cancelled.
	if r.parent != nil && r.parent.Err() != nil {
		return nil, nil, r.parent.Err()
	}
	r.wg.Add(1)
	workCtx, cancel := context.WithCancel(ctx)
	stopHook := context.AfterFunc(r.ctx, cancel)
	var once sync.Once
	return workCtx, func() { once.Do(func() { stopHook(); cancel(); r.wg.Done() }) }, nil
}

func (r *runIO) stop()         { r.mu.Lock(); r.closed = true; r.cancel(); r.mu.Unlock() }
func (r *runIO) closeAndWait() { r.stop(); r.wg.Wait() }
func (r *runIO) recordError(err error) {
	if err == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.err = errors.Join(r.err, err)
}
func (r *runIO) failure() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}

// eventSink serializes host events and preserves the first delivery failure.
type eventSink struct {
	mu       sync.Mutex
	request  harness.RunRequest
	callback harness.EventHandler
	err      error
}

func (s *eventSink) emit(ctx context.Context, ev harness.RunEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil || s.callback == nil {
		return s.err
	}
	ev.SessionID, ev.RunID = s.request.Session.ID, s.request.RunID
	s.err = s.callback(ctx, ev)
	return s.err
}

func (s *eventSink) failure() error { s.mu.Lock(); defer s.mu.Unlock(); return s.err }
