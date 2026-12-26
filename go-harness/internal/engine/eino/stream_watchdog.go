package eino

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

type streamPolicy struct {
	first, progress, heartbeat time.Duration
	toolGuard, reasonGuard     bool
}

func envDisabled(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "0", "false", "off":
		return true
	}
	return false
}

func modelStreamPolicy() (streamPolicy, error) {
	p := streamPolicy{first: 5 * time.Minute, progress: 3 * time.Minute, heartbeat: 45 * time.Second,
		toolGuard: !envDisabled("DEERFLOW_MODEL_TOOL_INPUT_GUARD"), reasonGuard: !envDisabled("DEERFLOW_MODEL_REASONING_GUARD")}
	for _, entry := range []struct {
		name  string
		value *time.Duration
	}{
		{"DEERFLOW_MODEL_FIRST_TOKEN_TIMEOUT", &p.first},
		{"DEERFLOW_MODEL_PROGRESS_TIMEOUT", &p.progress},
		{"DEERFLOW_MODEL_HEARTBEAT_TIMEOUT", &p.heartbeat},
	} {
		if value := strings.TrimSpace(os.Getenv(entry.name)); value != "" {
			d, err := time.ParseDuration(value)
			if err != nil || d < 0 {
				return p, fmt.Errorf("%s must be a non-negative duration", entry.name)
			}
			*entry.value = d
		}
	}
	return p, nil
}

type modelStreamKey struct{}

// One HTTP lifetime. Payload observation is single-reader; the timer, socket
// reader and downstream decoder can all update the deadlines concurrently.
type modelStream struct {
	attempt *modelAttempt
	policy  streamPolicy
	repeats streamRepeats

	mu               sync.Mutex
	cancel           context.CancelCauseFunc
	timer            *time.Timer
	semantic, silent time.Time
	active           bool
}

func streamFrom(ctx context.Context) *modelStream {
	s, _ := ctx.Value(modelStreamKey{}).(*modelStream)
	return s
}

func deadlineAfter(now time.Time, d time.Duration) time.Time {
	if d <= 0 {
		return time.Time{}
	}
	return now.Add(d)
}

func (s *modelStream) start(cancel context.CancelCauseFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancel = cancel
	now := time.Now()
	s.semantic = deadlineAfter(now, s.policy.first)
	s.schedule(now)
}

// Do not reset a timer on every token. On wakeup recheck under the lock so
// an old callback cannot terminate a stream whose deadline already moved.
func (s *modelStream) schedule(now time.Time) {
	deadline := s.semantic
	if !s.silent.IsZero() && (deadline.IsZero() || s.silent.Before(deadline)) {
		deadline = s.silent
	}
	if deadline.IsZero() || s.cancel == nil {
		return
	}
	if s.timer != nil {
		s.timer.Stop()
	}
	s.timer = time.AfterFunc(max(0, deadline.Sub(now)), s.expire)
}

func (s *modelStream) expire() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel == nil {
		return
	}
	now := time.Now()
	switch {
	case !s.semantic.IsZero() && !now.Before(s.semantic):
		if s.active {
			s.cancel(harness.StopProgressTimeout)
		} else {
			s.cancel(harness.StopFirstTokenTimeout)
		}
	case !s.silent.IsZero() && !now.Before(s.silent):
		s.cancel(harness.StopHeartbeatTimeout)
	default:
		s.schedule(now)
	}
}

func (s *modelStream) finish(cause error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.timer != nil {
		s.timer.Stop()
	}
	if s.cancel != nil {
		s.cancel(cause)
		s.cancel = nil
	}
}

func (s *modelStream) traffic(heartbeat bool) {
	if s.policy.heartbeat <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel == nil || (!heartbeat && s.silent.IsZero()) {
		return
	}
	first := s.silent.IsZero()
	now := time.Now()
	s.silent = now.Add(s.policy.heartbeat)
	if first {
		s.schedule(now)
	}
}

func (s *modelStream) progress() {
	s.attempt.progress()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel == nil {
		return
	}
	now := time.Now()
	s.semantic = deadlineAfter(now, s.policy.progress)
	if !s.active {
		s.active = true
		s.schedule(now)
	}
}
