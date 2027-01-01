package provider

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

type timeouts struct{ first, progress, heartbeat time.Duration }

func streamTimeouts() (timeouts, error) {
	limits := timeouts{5 * time.Minute, 3 * time.Minute, 45 * time.Second}
	for _, d := range []struct {
		name  string
		value *time.Duration
	}{
		{"DEERFLOW_MODEL_FIRST_TOKEN_TIMEOUT", &limits.first},
		{"DEERFLOW_MODEL_PROGRESS_TIMEOUT", &limits.progress},
		{"DEERFLOW_MODEL_HEARTBEAT_TIMEOUT", &limits.heartbeat},
	} {
		if value := strings.TrimSpace(os.Getenv(d.name)); value != "" {
			duration, err := time.ParseDuration(value)
			if err != nil || duration < 0 {
				return limits, fmt.Errorf("%s must be a non-negative duration", d.name)
			}
			*d.value = duration
		}
	}
	return limits, nil
}

// Observe raw traffic independently of ADK content deltas. A stream of
// keepalives must not postpone the first-token or progress deadline.
type watchdog struct {
	mu               sync.Mutex
	limits           timeouts
	cancel           context.CancelCauseFunc
	timer            *time.Timer
	semantic, silent time.Time
	active           bool
	cause            error
}

func (limits timeouts) start(r *http.Request) (*watchdog, *http.Request) {
	ctx, cancel := context.WithCancelCause(r.Context())
	w := &watchdog{cancel: cancel, limits: limits}
	if limits.first > 0 {
		w.semantic = time.Now().Add(limits.first)
		w.mu.Lock()
		w.schedule()
		w.mu.Unlock()
	}
	return w, r.WithContext(ctx)
}

func (w *watchdog) schedule() {
	if w.cancel == nil {
		return
	}
	deadline := w.semantic
	if !w.silent.IsZero() && (deadline.IsZero() || w.silent.Before(deadline)) {
		deadline = w.silent
	}
	if w.timer != nil {
		w.timer.Stop()
	}
	if deadline.IsZero() {
		return
	}
	w.timer = time.AfterFunc(time.Until(deadline), w.expire)
}
func (w *watchdog) expire() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cancel == nil {
		return
	}
	now := time.Now()
	switch {
	case !w.semantic.IsZero() && !now.Before(w.semantic):
		w.cause = harness.StopFirstTokenTimeout
		if w.active {
			w.cause = harness.StopProgressTimeout
		}
	case !w.silent.IsZero() && !now.Before(w.silent):
		w.cause = harness.StopHeartbeatTimeout
	default:
		w.schedule()
		return
	}
	w.cancel(w.cause)
	w.cancel = nil
}

func (w *watchdog) traffic() {
	if w.limits.heartbeat <= 0 {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	first := w.silent.IsZero()
	w.silent = time.Now().Add(w.limits.heartbeat)
	if first {
		w.schedule()
	}
}
func (w *watchdog) progress() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.semantic = time.Time{}
	if w.limits.progress > 0 {
		w.semantic = time.Now().Add(w.limits.progress)
	}
	if !w.active {
		w.active = true
		w.schedule()
	}
}
func (w *watchdog) close(err error) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.timer != nil {
		w.timer.Stop()
	}
	if w.cancel != nil {
		w.cancel(nil)
		w.cancel = nil
	}
	if w.cause != nil {
		return w.cause
	}
	return err
}

type watchedBody struct {
	io.ReadCloser
	watch *watchdog
}

func (b *watchedBody) Close() error { return b.watch.close(b.ReadCloser.Close()) }
func (b *watchedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		b.watch.mu.Lock()
		if b.watch.cause != nil {
			err = b.watch.cause
		}
		b.watch.mu.Unlock()
	}
	return n, err
}
