package circuitbreaker

import (
	"testing"
	"time"
)

func TestCircuitBreakerTripsHalfOpenProbesAndRecovers(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	reg := New(Config{
		FailureThreshold: 2,
		BaseCooldown:     30 * time.Second,
		MaxCooldown:      2 * time.Minute,
		Now:              func() time.Time { return now },
	})

	// First failure stays closed.
	if probe, _, ok := reg.Allow("openai|m1"); !ok || probe {
		t.Fatalf("expected initial allow without probe")
	}
	reg.RecordFailure("openai|m1")
	if probe, _, ok := reg.Allow("openai|m1"); !ok || probe {
		t.Fatalf("expected closed after 1 failure")
	}

	// Second failure opens the circuit for 30s.
	reg.RecordFailure("openai|m1")
	if _, retryAfter, ok := reg.Allow("openai|m1"); ok || retryAfter != 30*time.Second {
		t.Fatalf("expected open with 30s retryAfter, got ok=%v retryAfter=%v", ok, retryAfter)
	}
	// Independent keys remain unaffected.
	if _, _, ok := reg.Allow("openai|m2"); !ok {
		t.Fatalf("expected independent key to remain closed")
	}

	// After 30s, exactly one half-open probe is admitted.
	now = now.Add(30 * time.Second)
	if probe, _, ok := reg.Allow("openai|m1"); !ok || !probe {
		t.Fatalf("expected single half-open probe")
	}
	if _, retryAfter, ok := reg.Allow("openai|m1"); ok || retryAfter <= 0 {
		t.Fatalf("expected concurrent caller blocked while probe is in flight")
	}

	// Caller cancellation releases probe slot without escalating cooldown.
	reg.ReleaseProbe("openai|m1")
	if probe, _, ok := reg.Allow("openai|m1"); !ok || !probe {
		t.Fatalf("expected probe re-admitted after ReleaseProbe")
	}

	// Failed half-open probe re-opens with escalated 60s cooldown.
	reg.RecordFailure("openai|m1")
	if _, retryAfter, ok := reg.Allow("openai|m1"); ok || retryAfter != 60*time.Second {
		t.Fatalf("expected escalated 60s cooldown, got ok=%v retryAfter=%v", ok, retryAfter)
	}

	// Successful probe closes and resets state.
	now = now.Add(60 * time.Second)
	if probe, _, ok := reg.Allow("openai|m1"); !ok || !probe {
		t.Fatalf("expected probe after escalated cooldown")
	}
	reg.RecordSuccess("openai|m1")
	if probe, _, ok := reg.Allow("openai|m1"); !ok || probe {
		t.Fatalf("expected closed after success")
	}
}
