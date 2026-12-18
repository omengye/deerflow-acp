package eino

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	openaiapi "github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/circuitbreaker"
)

func TestProviderCircuitBreakerFastFailsAfterConsecutiveFailuresAndResets(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	var calls atomic.Int32
	shouldFail := atomic.Bool{}
	shouldFail.Store(true)

	fake := &scriptedModel{stream: func(_ context.Context, _ int, _ []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
		calls.Add(1)
		if shouldFail.Load() {
			// Return a non-retryable ErrModelUnavailable (as if streaming failed
			// after headers or retries exhausted) so the test does not sleep.
			return nil, harness.ErrModelUnavailable
		}
		return textStream("recovered"), nil
	}}
	e := newTestEngine(t, Config{ChatModel: fake, Model: "fixture"})
	e.breaker = circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold: 2,
		BaseCooldown:     30 * time.Second,
		MaxCooldown:      2 * time.Minute,
		Now:              func() time.Time { return now },
	})

	// Two consecutive failures trip the circuit.
	for i := 0; i < 2; i++ {
		_, err := e.Run(context.Background(), request("cb-fail"), nil, nil)
		if !errors.Is(err, harness.ErrModelUnavailable) {
			t.Fatalf("attempt %d expected ErrModelUnavailable, got %v", i, err)
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 model calls before trip, got %d", calls.Load())
	}

	// Third run must fast-fail without touching the provider.
	_, err := e.Run(context.Background(), request("cb-fastfail"), nil, nil)
	var openErr *harness.ProviderCircuitOpenError
	if !errors.As(err, &openErr) || openErr.Model != "fixture" || openErr.RetryAfter != 30*time.Second {
		t.Fatalf("expected ProviderCircuitOpenError(30s), got %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("circuit open must not invoke provider; calls=%d", calls.Load())
	}

	// Advancing past cooldown admits a half-open probe and recovers on success.
	shouldFail.Store(false)
	now = now.Add(30 * time.Second)
	res, err := e.Run(context.Background(), request("cb-recover"), nil, nil)
	if err != nil || res.StopReason != "end_turn" {
		t.Fatalf("expected recovery after cooldown, res=%+v err=%v", res, err)
	}
	if calls.Load() != 3 {
		t.Fatalf("expected 3rd call for probe, got %d", calls.Load())
	}
}

func TestProviderCircuitBreakerIgnoresClientErrorsAndCancellation(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	fake := &scriptedModel{stream: func(_ context.Context, _ int, _ []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
		return nil, &openaiapi.APIError{HTTPStatusCode: http.StatusBadRequest, Message: "invalid request"}
	}}
	e := newTestEngine(t, Config{ChatModel: fake, Model: "fixture"})
	e.breaker = circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold: 1,
		BaseCooldown:     30 * time.Second,
		Now:              func() time.Time { return now },
	})

	_, err := e.Run(context.Background(), request("cb-400"), nil, nil)
	if err == nil {
		t.Fatalf("expected 400 error")
	}
	var openErr *harness.ProviderCircuitOpenError
	if errors.As(err, &openErr) {
		t.Fatalf("400 error must not open circuit")
	}
	// Next call is still admitted (not circuit-open).
	_, err = e.Run(context.Background(), request("cb-400-2"), nil, nil)
	if errors.As(err, &openErr) {
		t.Fatalf("subsequent call after 400 must not be circuit-open")
	}
}
