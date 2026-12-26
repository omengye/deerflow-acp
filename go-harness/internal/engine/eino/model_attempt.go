package eino

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/telemetry"
)

// One object per admission. SDK readers can report progress before the ADK
// sees its first assembled message (in particular for Generate and Responses).
type modelAttempt struct {
	number        int
	prefix        string
	bypassCache   bool
	route         cacheRoute
	marked        bool
	cancelRead    func()
	first         atomic.Pointer[time.Time]
	reportedCache atomic.Pointer[int64]
	output        atomic.Bool
}

type modelAttemptKey struct{}

func attemptFrom(ctx context.Context) *modelAttempt {
	a, _ := ctx.Value(modelAttemptKey{}).(*modelAttempt)
	return a
}

func (a *modelAttempt) progress() {
	a.output.Store(true)
	if a.first.Load() == nil {
		now := time.Now()
		a.first.CompareAndSwap(nil, &now)
	}
}

func (a *modelAttempt) reportCache(tokens int64) {
	if tokens >= 0 {
		a.reportedCache.Store(&tokens)
	}
}

func effectiveMessage(msg *schema.Message) bool {
	if msg == nil {
		return false
	}
	if msg.Content != "" || msg.ReasoningContent != "" || len(msg.AssistantGenMultiContent) > 0 {
		return true
	}
	for _, call := range msg.ToolCalls {
		if call.ID != "" || call.Function.Name != "" || call.Function.Arguments != "" {
			return true
		}
	}
	return false
}

func modelStopReason(err error, complete bool) string {
	var stop harness.ModelStreamStop
	var quota *budgetError
	switch {
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	case errors.As(err, &quota):
		return "budget"
	case errors.As(err, &stop):
		return string(stop)
	case errors.Is(err, errCacheControlRejected):
		return "cache_control_rejected"
	case errors.Is(err, harness.ErrModelRateLimited):
		return "rate_limited"
	case errors.Is(err, harness.ErrModelUnavailable):
		return "unavailable"
	case errors.Is(err, harness.ErrModelResponseInvalid):
		return "invalid_response"
	case err != nil || !complete:
		return "failed"
	default:
		return "completed"
	}
}

func (r *modelReservation) timing(ctx context.Context, end time.Time, reason string) *harness.ModelTiming {
	u := r.currentUsage()
	t := &harness.ModelTiming{
		StartedAt: r.startedAt, DurationMS: end.Sub(r.startedAt).Milliseconds(),
		StopReason: reason, FinishReason: r.finishReason, RequestAttempt: 1,
		Estimated: u.Estimated, InputTokens: u.InputTokens, OutputTokens: u.OutputTokens,
	}
	first := r.firstTokenAt
	cacheKnown := u.CachedTokens > 0
	if a := attemptFrom(ctx); a != nil {
		t.RequestAttempt = a.number
		if at := a.first.Load(); at != nil {
			first = *at
		}
		if reported := a.reportedCache.Load(); reported != nil {
			cacheKnown = true
			u.CachedTokens = max(u.CachedTokens, *reported)
		}
	}
	if !first.IsZero() {
		ms := first.Sub(r.startedAt).Milliseconds()
		t.FirstTokenMS = &ms
	}
	if !u.Estimated && cacheKnown && u.InputTokens > 0 && u.CachedTokens >= 0 && u.CachedTokens <= u.InputTokens {
		uncached := u.InputTokens - u.CachedTokens
		ratio := float64(u.CachedTokens) / float64(u.InputTokens)
		t.CachedTokens = &u.CachedTokens
		t.UncachedTokens = &uncached
		t.CacheHitRatio = &ratio
	}
	return t
}

func traceModelTiming(span *telemetry.Span, t *harness.ModelTiming, reasoning int64) {
	if span == nil {
		return
	}
	span.SetAttrs(
		telemetry.Int64("deerflow.model.request_attempt", int64(t.RequestAttempt)),
		telemetry.Int64("deerflow.model.duration_ms", t.DurationMS),
		telemetry.String("deerflow.model.stop_reason", t.StopReason),
		telemetry.Bool("deerflow.model.estimated", t.Estimated),
		telemetry.Int64("gen_ai.usage.input_tokens", t.InputTokens),
		telemetry.Int64("gen_ai.usage.output_tokens", t.OutputTokens),
		telemetry.Int64("gen_ai.usage.reasoning_tokens", reasoning),
	)
	if t.FirstTokenMS != nil {
		span.SetAttr(telemetry.Int64("deerflow.model.first_token_ms", *t.FirstTokenMS))
	}
	if t.FinishReason != "" {
		span.SetAttr(telemetry.String("deerflow.model.finish_reason", t.FinishReason))
	}
	if t.CachedTokens != nil {
		span.SetAttrs(telemetry.Int64("gen_ai.usage.cached_tokens", *t.CachedTokens), telemetry.Int64("deerflow.model.uncached_tokens", *t.UncachedTokens),
			telemetry.Int64("deerflow.model.cache_hit_per_mille", int64(*t.CacheHitRatio*1000)))
	}
}
