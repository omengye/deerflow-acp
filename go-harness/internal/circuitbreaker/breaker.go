// Package circuitbreaker provides lightweight in-memory circuit breakers for
// upstream model providers and MCP servers so repeated infrastructure failures
// fast-fail instead of repeatedly waiting through full retry/connect timeouts.
package circuitbreaker

import (
	"sync"
	"time"
)

const (
	DefaultFailureThreshold = 2
	DefaultBaseCooldown     = 30 * time.Second
	DefaultMaxCooldown      = 2 * time.Minute
	halfOpenWaitHint        = 2 * time.Second
)

// Config tunes consecutive-failure tripping and cooldown escalation.
type Config struct {
	FailureThreshold int
	BaseCooldown     time.Duration
	MaxCooldown      time.Duration
	Now              func() time.Time
}

type state int

const (
	stateClosed state = iota
	stateOpen
	stateHalfOpen
)

type entry struct {
	state         state
	failures      int
	openUntil     time.Time
	cooldown      time.Duration
	probeInFlight bool
}

// Registry maintains independent circuit breakers keyed by logical upstream
// identity (such as provider+baseURL+model or MCP server name).
type Registry struct {
	mu      sync.Mutex
	cfg     Config
	entries map[string]*entry
}

func New(cfg Config) *Registry {
	if cfg.FailureThreshold <= 0 {
		cfg.FailureThreshold = DefaultFailureThreshold
	}
	if cfg.BaseCooldown <= 0 {
		cfg.BaseCooldown = DefaultBaseCooldown
	}
	if cfg.MaxCooldown < cfg.BaseCooldown {
		cfg.MaxCooldown = max(DefaultMaxCooldown, cfg.BaseCooldown)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Registry{
		cfg:     cfg,
		entries: make(map[string]*entry),
	}
}

// Allow checks whether an attempt against key may proceed.
// When ok is false, retryAfter indicates how long callers should wait before
// the circuit transitions to half-open. When probe is true, the caller owns
// the single half-open probe slot and must call RecordSuccess, RecordFailure,
// or ReleaseProbe when finished.
func (r *Registry) Allow(key string) (probe bool, retryAfter time.Duration, ok bool) {
	if r == nil || key == "" {
		return false, 0, true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	e, exists := r.entries[key]
	if !exists || e.state == stateClosed {
		return false, 0, true
	}
	now := r.cfg.Now()
	switch e.state {
	case stateOpen:
		if now.Before(e.openUntil) {
			return false, e.openUntil.Sub(now), false
		}
		e.state = stateHalfOpen
		e.probeInFlight = true
		return true, 0, true
	case stateHalfOpen:
		if e.probeInFlight {
			return false, halfOpenWaitHint, false
		}
		e.probeInFlight = true
		return true, 0, true
	default:
		return false, 0, true
	}
}

// RecordSuccess resets failures and closes the circuit for key.
func (r *Registry) RecordSuccess(key string) {
	if r == nil || key == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.entries, key)
}

// RecordFailure records an infrastructure failure for key and opens (or
// re-opens with escalated cooldown) the circuit when the threshold is reached.
func (r *Registry) RecordFailure(key string) {
	if r == nil || key == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.entries[key]
	if e == nil {
		e = &entry{}
		r.entries[key] = e
	}
	now := r.cfg.Now()
	if e.state == stateHalfOpen {
		next := e.cooldown * 2
		if next < r.cfg.BaseCooldown {
			next = r.cfg.BaseCooldown
		}
		if next > r.cfg.MaxCooldown {
			next = r.cfg.MaxCooldown
		}
		e.state = stateOpen
		e.cooldown = next
		e.openUntil = now.Add(next)
		e.probeInFlight = false
		return
	}
	e.failures++
	if e.failures >= r.cfg.FailureThreshold {
		e.state = stateOpen
		e.cooldown = r.cfg.BaseCooldown
		e.openUntil = now.Add(r.cfg.BaseCooldown)
		e.probeInFlight = false
	}
}

// ReleaseProbe releases a half-open probe slot without counting an upstream
// failure (for example, when the caller cancelled before receiving a response).
func (r *Registry) ReleaseProbe(key string) {
	if r == nil || key == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if e := r.entries[key]; e != nil && e.state == stateHalfOpen {
		e.probeInFlight = false
	}
}

// Reset clears the circuit state for a single key.
func (r *Registry) Reset(key string) {
	if r == nil || key == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.entries, key)
}

// ResetAll clears all circuit breaker entries.
func (r *Registry) ResetAll() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	clear(r.entries)
}
