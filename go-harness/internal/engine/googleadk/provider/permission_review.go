package provider

import (
	"context"
	"errors"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/permissionreview"
	"github.com/omengye/deerflow-acp/go-harness/internal/telemetry"
	"google.golang.org/genai"
)

// A reviewer is shared by the service. Bind accounting to the caller for one
// review batch, never to the shared reviewer or the route chosen for inference.
type reviewAttemptKey struct{}
type ReviewAttempt func(context.Context, *Text, string, TextRequest) (TextResult, error)

func WithReviewAttempt(ctx context.Context, fn ReviewAttempt) context.Context {
	return context.WithValue(ctx, reviewAttemptKey{}, fn)
}

func NewPermissionReviewer(ctx context.Context, route harness.ModelRoute, thinking ...harness.ThinkingConfig) (*permissionreview.Reviewer, error) {
	var tuning harness.ThinkingConfig
	if len(thinking) != 0 {
		tuning = thinking[0]
	}
	text, err := NewReviewText(ctx, route, tuning)
	if err != nil {
		return nil, errors.New("cannot initialize permission review model")
	}
	gate := make(chan struct{}, 4)
	return &permissionreview.Reviewer{Model: route.Model, Generate: func(ctx context.Context, payload []byte) (string, harness.Usage, error) {
		ctx, span := telemetry.StartSpan(ctx, "deerflow.permission_review", telemetry.SpanKindInternal, telemetry.String("gen_ai.request.model", route.Model))
		defer span.End()
		select {
		case gate <- struct{}{}:
			defer func() { <-gate }()
		case <-ctx.Done():
			return "", harness.Usage{}, ctx.Err()
		}
		req := TextRequest{System: permissionreview.Instruction, User: string(payload), MaxOutputTokens: 4096}
		generate := func() (TextResult, error) {
			if attempt, _ := ctx.Value(reviewAttemptKey{}).(ReviewAttempt); attempt != nil {
				return attempt(ctx, text, route.Model, req)
			}
			// Unbound, independently invoked reviewers have no run budget.
			// Never fall back to free inference inside a durable attempt.
			if _, scoped := budget.ScopeFromContext(ctx); scoped {
				return TextResult{}, budget.ErrScope
			}
			return text.Generate(ctx, req)
		}
		answer, err := generate()
		deadline, bounded := ctx.Deadline()
		// Retry a transient HTTP rejection or network drop once. A cancelled
		// request, an interrupted stream or a joined accounting error is never replayed.
		var rejected *httpFailure
		var transient *transientModelError
		if ctx.Err() == nil && (errors.As(err, &rejected) || errors.As(err, &transient)) && OnlyModelFailure(err) &&
			(errors.Is(err, harness.ErrModelRateLimited) || errors.Is(err, harness.ErrModelUnavailable)) &&
			(!bounded || time.Until(deadline) > 3*time.Second) {
			select {
			case <-ctx.Done():
			case <-time.After(500 * time.Millisecond):
				answer, err = generate()
			}
		}
		if err != nil {
			// Never forward a raw error or mistake a joined ledger failure
			// for a provider rejection. Classify the final attempt only.
			if OnlyModelFailure(err) {
				switch {
				case errors.As(err, &rejected):
					return "", harness.Usage{}, errors.Join(permissionreview.ErrReviewUnavailable, &httpFailure{status: rejected.status})
				case errors.As(err, &transient):
					return "", harness.Usage{}, errors.Join(permissionreview.ErrReviewUnavailable, permissionreview.ErrReviewNetwork)
				}
			}
			return "", harness.Usage{}, permissionreview.ErrReviewUnavailable
		}
		u := harness.Usage{Estimated: true, InputTokens: int64(len(req.System) + len(req.User)), OutputTokens: int64(len(answer.Text))}
		if actual := answer.Usage; actual != nil && actual.InputTokens > 0 && actual.OutputTokens > 0 && actual.TotalTokens == actual.InputTokens+actual.OutputTokens {
			u = *actual
		}
		u.TotalTokens = u.InputTokens + u.OutputTokens
		switch answer.Finish {
		case genai.FinishReasonStop:
			return answer.Text, u, nil
		case genai.FinishReasonMaxTokens:
			return "", u, permissionreview.ErrReviewTruncated
		default:
			return "", u, permissionreview.ErrReviewIncomplete
		}
	}}, nil
}
