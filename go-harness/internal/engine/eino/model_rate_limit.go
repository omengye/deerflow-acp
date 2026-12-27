package eino

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"syscall"
	"time"

	openaiapi "github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/schema"
	openaisdk "github.com/meguminnnnnnnnn/go-openai"
	"github.com/omengye/deerflow-acp/go-harness/harness"
)

const maxModelRateLimitRetries = 3

// Responses can produce arguments before its SDK publishes a message. A late
// provider error must not trigger the ADK's empty-context-overflow retry.
var errModelOutputStarted = errors.New("provider already returned output")

func (a *modelAttempt) protectPartialOutput(err error) error {
	if err != nil && a != nil && a.output.Load() && errors.Is(err, harness.ErrContextLimit) {
		return errors.Join(err, errModelOutputStarted)
	}
	return err
}

// Transient provider failures (5xx, overload, dropped connections) are retried
// more patiently than 429s so a multi-hour task survives a short outage:
// 2s, 4s, 8s, 16s, 32s, 60s (about two minutes in total).
const maxModelTransientRetries = 6
const maxModelTransientBackoff = 60 * time.Second

func transientStatus(code int) bool {
	switch code {
	case http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout, 529:
		return true
	}
	return false
}

// modelTransientResponse classifies one error node. Cancellation and caller
// deadlines are never transient, even when wrapped by a network error.
func modelTransientResponse(err error) bool {
	var stop harness.ModelStreamStop
	if errors.As(err, &stop) || errors.Is(err, errCacheControlRejected) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	switch api := err.(type) {
	case *openaiapi.APIError:
		return transientStatus(api.HTTPStatusCode)
	case *openaisdk.RequestError:
		return transientStatus(api.HTTPStatusCode)
	case *url.Error, *net.OpError:
		return true
	}
	return err == io.ErrUnexpectedEOF || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED)
}

func modelRateLimitResponse(err error) bool {
	switch api := err.(type) {
	case *openaiapi.APIError:
		return api.HTTPStatusCode == http.StatusTooManyRequests
	case *openaisdk.RequestError:
		return api.HTTPStatusCode == http.StatusTooManyRequests
	}
	return false
}

func classifyModelRateLimitError(err error) error {
	if errors.Is(err, harness.ErrModelRateLimited) {
		return err
	}
	_, found := removeErrorLeaves(err, modelRateLimitResponse)
	if !found {
		return err
	}
	return fmt.Errorf("%w: %w", harness.ErrModelRateLimited, err)
}

func classifyModelTransportError(err error) error {
	if errors.Is(err, harness.ErrModelUnavailable) {
		return err
	}
	if _, found := removeErrorLeaves(err, modelTransientResponse); found {
		return fmt.Errorf("%w: %w", harness.ErrModelUnavailable, err)
	}
	return err
}

// Opening HTTP/SSE is not the first model output. SDKs can return a reader
// after response headers and report a reset on its first Recv. Peek one value
// at the provider boundary so that this empty attempt can use the same bounded,
// metered retry as an initial connection failure. Once any value is delivered,
// including reasoning, usage or a tool-call delta, never replay the stream.
func primeModelStream(source *schema.StreamReader[*schema.Message]) (*schema.StreamReader[*schema.Message], error) {
	readers := source.Copy(2)
	probe, output := readers[0], readers[1]
	defer probe.Close()
	_, err := probe.Recv()
	if err == nil || errors.Is(err, io.EOF) {
		return output, nil
	}
	defer output.Close()
	// Join terminal provider cleanup before the next reservation. A malformed
	// producer that sends output after an error cannot certify an empty stream.
	empty := true
	for {
		message, next := probe.Recv()
		if errors.Is(next, io.EOF) {
			break
		}
		if message != nil {
			empty = false
		}
		err = errors.Join(err, next)
	}
	if empty {
		return nil, rejectedRateLimitRequest(err)
	}
	return nil, classifyModelTransportError(classifyModelRateLimitError(err))
}

// Only the provider boundary can certify that a request was rejected before
// opening a stream. A 429 discovered after streaming starts is classified for
// display, but must never replay partial output or tool calls.
type rejectedModelRequest struct {
	cause     error
	transient bool
}

func (e *rejectedModelRequest) Error() string { return e.cause.Error() }
func (e *rejectedModelRequest) Unwrap() error { return e.cause }

func rejectedRateLimitRequest(err error) error {
	if remaining, found := removeErrorLeaves(err, modelTransientResponse); found && remaining == nil {
		return &rejectedModelRequest{cause: classifyModelTransportError(err), transient: true}
	}
	remaining, found := removeErrorLeaves(err, modelRateLimitResponse)
	if !found || remaining != nil {
		return classifyModelRateLimitError(err)
	}
	return &rejectedModelRequest{cause: classifyModelRateLimitError(err)}
}

func retryableModelRateLimit(err error) bool {
	_, ok := retryableRejection(err)
	return ok
}

// retryableRejection reports whether every failure leaf was certified as
// rejected before a stream opened, and whether any of them was transient.
func retryableRejection(err error) (transient, ok bool) {
	remaining, found := removeErrorLeaves(err, func(leaf error) bool {
		rejected, is := leaf.(*rejectedModelRequest)
		if is && rejected.transient {
			transient = true
		}
		return is
	})
	return transient, found && remaining == nil
}

func circuitBreakerFailure(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	return errors.Is(err, harness.ErrModelUnavailable) || errors.Is(err, harness.ErrModelRateLimited)
}

// Retry the same model boundary, never the agent run or its tools. Each call
// goes through a fresh tracked reservation and settles before the next one.
// Auxiliary models retain their existing caller-owned failure/retry policies.
func retryRejectedModel[T any](ctx context.Context, m *trackedModel, call func(context.Context) (T, error)) (T, error) {
	probe := false
	if m.breaker != nil && m.circuitKey != "" {
		var retryAfter time.Duration
		var allowed bool
		probe, retryAfter, allowed = m.breaker.Allow(m.circuitKey)
		if !allowed {
			var zero T
			return zero, &harness.ProviderCircuitOpenError{Model: m.modelName, RetryAfter: retryAfter}
		}
	}
	recordOutcome := func(err error) {
		if m.breaker == nil || m.circuitKey == "" {
			return
		}
		switch {
		case err == nil:
			m.breaker.RecordSuccess(m.circuitKey)
		case circuitBreakerFailure(ctx, err):
			m.breaker.RecordFailure(m.circuitKey)
		case probe:
			m.breaker.ReleaseProbe(m.circuitKey)
		}
	}
	bypassCache := false
	for attempt, retries := 1, 0; ; attempt++ {
		info := &modelAttempt{number: attempt, bypassCache: bypassCache}
		if m.nativeEndpoint {
			info.prefix = m.stablePrefix
		}
		result, err := call(context.WithValue(ctx, modelAttemptKey{}, info))
		err = info.protectPartialOutput(err)
		if !m.nativeEndpoint || ctx.Err() != nil {
			recordOutcome(err)
			return result, err
		}
		// A compatibility retry has no backoff and consumes a new reservation.
		// A joined storage/budget failure must remain terminal.
		if !bypassCache && info.marked && !info.output.Load() {
			if remaining, found := removeErrorLeaves(err, func(e error) bool { return e == errCacheControlRejected }); found && remaining == nil {
				if failure := m.io.failure(); failure != nil {
					recordOutcome(err)
					return result, errors.Join(err, failure)
				}
				info.route.reject()
				bypassCache = true
				continue
			}
		}
		transient, retryable := retryableRejection(err)
		limit, delay := maxModelRateLimitRetries, time.Second<<retries
		if transient {
			limit, delay = maxModelTransientRetries, min(2*time.Second<<retries, maxModelTransientBackoff)
		}
		if retries >= limit || !retryable || info.output.Load() {
			recordOutcome(err)
			return result, err
		}
		if failure := m.io.failure(); failure != nil {
			recordOutcome(err)
			return result, errors.Join(err, failure)
		}
		retries++
		// Waiting must join cancellation without occupying a role's model/tool
		// concurrency slot; the next actual request acquires its own slot.
		work, finish, waitErr := m.io.begin(ctx)
		if waitErr == nil {
			m.showRetry(work, err, retries, limit, delay)
			waitErr = waitModelRateLimit(work, delay)
			m.showRetry(context.WithoutCancel(work), nil, 0, 0, 0)
			finish()
		}
		if waitErr != nil {
			if probe && m.breaker != nil && m.circuitKey != "" {
				m.breaker.ReleaseProbe(m.circuitKey)
			}
			var zero T
			return zero, waitErr
		}
	}
}

func (m *trackedModel) showRetry(ctx context.Context, cause error, attempt, limit int, delay time.Duration) {
	if m.role || m.sink == nil || !m.nativeEndpoint || IsDelegatedToolContext(ctx) {
		return
	}
	update := &harness.ModelRetry{}
	if attempt > 0 {
		update.Attempt, update.Limit, update.RetryAtMs = attempt, limit, time.Now().Add(delay).UnixMilli()
		var api *openaiapi.APIError
		var request *openaisdk.RequestError
		switch {
		case errors.As(cause, &api):
			update.StatusCode = api.HTTPStatusCode
		case errors.As(cause, &request):
			update.StatusCode = request.HTTPStatusCode
		case errors.Is(cause, harness.ErrModelRateLimited):
			update.StatusCode = 429
		}
	}
	_ = m.sink.emit(ctx, harness.RunEvent{Kind: "model_retry", ModelRetry: update})
}

func waitModelRateLimit(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ctx.Err()
	}
}
