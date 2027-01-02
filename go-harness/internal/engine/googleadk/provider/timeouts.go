package provider

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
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

// heartbeat arms or resets the keepalive silent timer ONLY when an SSE
// keepalive/comment/ping frame is observed. Non-keepalive streams remain
// governed by first-token and progress timeouts rather than a 45s cap.
func (w *watchdog) heartbeat() {
	w.traffic()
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

// sseWatchBody streams response bytes with zero full-body buffering. It inspects
// only the first 64 bytes of each SSE line to arm/reset the keepalive heartbeat
// watchdog on SSE comments (:...) or ping/keepalive frames, and records whether
// any non-keepalive payload bytes arrived.
type sseWatchBody struct {
	io.ReadCloser
	watch    *watchdog
	sse      bool
	seenData atomic.Bool
	lineBuf  [64]byte
	lineLen  int
	inLine   bool
}

func (b *sseWatchBody) HasData() bool { return b.seenData.Load() }

func (b *sseWatchBody) Close() error { return b.watch.close(b.ReadCloser.Close()) }

func (b *sseWatchBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		if !b.sse {
			b.seenData.Store(true)
		} else {
			b.scanSSE(p[:n])
		}
	}
	if err != nil {
		b.watch.mu.Lock()
		if b.watch.cause != nil {
			err = b.watch.cause
		}
		b.watch.mu.Unlock()
	}
	return n, err
}

func (b *sseWatchBody) scanSSE(chunk []byte) {
	for _, ch := range chunk {
		if ch == '\n' {
			b.finishLine()
			continue
		}
		if ch == '\r' {
			continue
		}
		b.inLine = true
		if b.lineLen < len(b.lineBuf) {
			b.lineBuf[b.lineLen] = ch
			b.lineLen++
		}
	}
}

func (b *sseWatchBody) finishLine() {
	if !b.inLine || b.lineLen == 0 {
		b.lineLen = 0
		b.inLine = false
		return
	}
	line := strings.TrimSpace(string(b.lineBuf[:b.lineLen]))
	b.lineLen = 0
	b.inLine = false
	if line == "" {
		return
	}
	if isSSEKeepaliveLine(line) {
		b.watch.heartbeat()
		return
	}
	b.seenData.Store(true)
}

func isSSEKeepaliveLine(line string) bool {
	if strings.HasPrefix(line, ":") {
		return true
	}
	lower := strings.ToLower(line)
	if strings.HasPrefix(lower, "event:") {
		ev := strings.TrimSpace(strings.TrimPrefix(lower, "event:"))
		return ev == "ping" || ev == "keepalive" || ev == "keep-alive" || ev == "heartbeat"
	}
	if strings.HasPrefix(lower, "data:") {
		payload := strings.TrimSpace(strings.TrimPrefix(lower, "data:"))
		if payload == "" || payload == "ping" || payload == "keepalive" {
			return true
		}
		if strings.HasPrefix(payload, "{") &&
			(strings.Contains(payload, `"type":"ping"`) || strings.Contains(payload, `"type": "ping"`) ||
				strings.Contains(payload, `"type":"keepalive"`) || strings.Contains(payload, `"type": "keepalive"`)) {
			return true
		}
	}
	return false
}
