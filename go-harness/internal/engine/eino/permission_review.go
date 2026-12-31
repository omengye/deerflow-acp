package eino

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/permissionreview"
	"github.com/omengye/deerflow-acp/go-harness/internal/telemetry"
)

// Use the exact adapter pinned for this call. Never discover a service for
// review or forward arbitrary Extra values, schema defaults or examples.
func (o toolOrigin) reviewInfo(ctx context.Context) json.RawMessage {
	if o.Server == "" || o.Original == "" {
		return nil
	}
	var info *schema.ToolInfo
	var err error
	if o.adapter != nil {
		info, err = o.adapter.Info(ctx)
	} else if o.HasDefinition() {
		info, err = o.Definition()
	}
	if err != nil || info == nil || info.Name != o.Name {
		return nil
	}
	type parameter struct {
		Type        string `json:"type,omitempty"`
		Description string `json:"description,omitempty"`
	}
	var meta struct {
		Description string               `json:"description,omitempty"`
		Parameters  map[string]parameter `json:"parameters,omitempty"`
		Required    []string             `json:"required,omitempty"`
		Hints       map[string]bool      `json:"annotations,omitempty"`
	}
	meta.Description = info.Desc
	if spec, err := info.ToJSONSchema(); err == nil && spec != nil && spec.Properties != nil {
		meta.Parameters = make(map[string]parameter)
		meta.Required = spec.Required
		for pair := spec.Properties.Oldest(); pair != nil; pair = pair.Next() {
			if v := pair.Value; v != nil {
				meta.Parameters[pair.Key] = parameter{Type: v.Type, Description: v.Description}
			}
		}
	}
	if hints, ok := info.Extra["mcp.annotations"].(map[string]any); ok {
		meta.Hints = make(map[string]bool)
		for _, name := range []string{"readOnlyHint", "destructiveHint", "idempotentHint", "openWorldHint"} {
			if v, ok := hints[name].(bool); ok {
				meta.Hints[name] = v
			}
		}
	}
	raw, err := json.Marshal(meta)
	if err != nil || len(raw) > 4096 || len(raw) <= 2 || permissionreview.Sensitive(raw) {
		return nil
	}
	return raw
}

func permissionReviewTuning(route harness.ModelRoute, thinking harness.ThinkingConfig) *roleModelTuning {
	tuning := &roleModelTuning{api: route.API, provider: strings.ToLower(route.Provider)}
	switch thinking.Parameter {
	case "enable_thinking":
		tuning.extraFields = map[string]any{"enable_thinking": false}
	case "thinking_type":
		tuning.extraFields = map[string]any{"thinking": map[string]any{"type": "disabled"}}
	case "reasoning_effort":
		tuning.effort = "none"
	default:
		return nil
	}
	return tuning
}

func validReviewFinishReason(reason string) bool {
	return strings.EqualFold(reason, "stop") || strings.EqualFold(reason, "end_turn")
}

func isRetryableReviewError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, harness.ErrModelRateLimited) || errors.Is(err, harness.ErrModelUnavailable) {
		return true
	}
	_, retryable := retryableRejection(err)
	return retryable
}

func hasRetryHeadroom(ctx context.Context, minRemaining time.Duration) bool {
	deadline, ok := ctx.Deadline()
	if !ok {
		return true
	}
	return time.Until(deadline) > minRemaining
}

// Use a fresh unbound model, never an agent, its prompts or its conversation.
// Only accounting and cancellation are shared with the parent tool.
func NewPermissionReviewer(ctx context.Context, route harness.ModelRoute, thinking ...harness.ThinkingConfig) (*permissionreview.Reviewer, error) {
	chat, err := newModel(ctx, Config{ProviderOwnsKey: route.ProviderOwnsKey, API: route.API, Provider: route.Provider, APIKey: route.APIKey, BaseURL: route.BaseURL, Model: route.Model, OutputTokenParameter: route.OutputTokenParameter, Network: route.Network}, route.Model)
	if err != nil {
		return nil, errors.New("cannot initialize permission review model")
	}
	var tuning *roleModelTuning
	if len(thinking) > 0 {
		tuning = permissionReviewTuning(route, thinking[0])
	}
	gate := make(chan struct{}, 4)
	return &permissionreview.Reviewer{Model: route.Model, Generate: func(ctx context.Context, payload []byte) (string, harness.Usage, error) {
		ctx, span := telemetry.StartSpan(ctx, "deerflow.permission_review", telemetry.SpanKindInternal,
			telemetry.String("gen_ai.request.model", route.Model),
		)
		defer span.End()
		select {
		case gate <- struct{}{}:
			defer func() { <-gate }()
		case <-ctx.Done():
			return "", harness.Usage{}, ctx.Err()
		}
		input := []*schema.Message{schema.SystemMessage(permissionreview.Instruction), schema.UserMessage(string(payload))}
		opts := []model.Option{model.WithMaxTokens(4096)}
		generateOnce := func() (*schema.Message, error) {
			if mw, ok := ctx.Value(permissionReviewKey{}).(*toolMiddleware); ok && mw.budget != nil && mw.io != nil {
				tracker := &trackedModel{inner: chat, modelName: route.Model, budget: mw.budget, io: mw.io, sink: mw.sink, tuning: tuning, permissionReview: true}
				// Bounded single-shot request; never run agent retries or apply steering to review.
				return tracker.generateAttempt(ctx, input, opts...)
			}
			return chat.Generate(ctx, input, tuning.options(opts)...)
		}
		answer, err := generateOnce()
		if err != nil && ctx.Err() == nil && isRetryableReviewError(err) && hasRetryHeadroom(ctx, 3*time.Second) {
			select {
			case <-ctx.Done():
			case <-time.After(500 * time.Millisecond):
				answer, err = generateOnce()
			}
		}
		var u harness.Usage
		if err != nil || answer == nil {
			return "", u, permissionreview.ErrReviewUnavailable
		}
		u = harness.Usage{Estimated: true, InputTokens: int64(len(permissionreview.Instruction) + len(payload)), OutputTokens: int64(len(answer.Content))}
		if meta := answer.ResponseMeta; meta != nil && validSkillModelUsage(meta.Usage) {
			u = harness.Usage{InputTokens: int64(meta.Usage.PromptTokens), OutputTokens: int64(meta.Usage.CompletionTokens)}
		}
		u.TotalTokens = u.InputTokens + u.OutputTokens
		if len(answer.ToolCalls) != 0 || answer.Role != schema.Assistant || answer.ResponseMeta == nil {
			return "", u, permissionreview.ErrReviewIncomplete
		}
		finish := answer.ResponseMeta.FinishReason
		if strings.EqualFold(finish, "length") || strings.EqualFold(finish, "max_tokens") {
			return "", u, permissionreview.ErrReviewTruncated
		}
		if !validReviewFinishReason(finish) {
			return "", u, permissionreview.ErrReviewIncomplete
		}
		return answer.Content, u, nil
	}}, nil
}

type permissionReviewKey struct{}

type reviewDenial struct{ reason string }

func (d *reviewDenial) Error() string { return harness.ErrPermissionDenied.Error() }
func (d *reviewDenial) Unwrap() error { return harness.ErrPermissionDenied }

func deniedToolResult(err error) string {
	if errors.Is(err, errSteered) {
		return "Not executed. Reassess this action using the newer user instruction before proceeding."
	}
	const msg = "Tool permission denied; no operation was performed."
	var denied *reviewDenial
	if errors.As(err, &denied) {
		return msg + " Independent review: " + denied.reason + ". Do not retry this action or bypass the restriction. Continue only with a safe step within the user's request."
	}
	return msg
}
