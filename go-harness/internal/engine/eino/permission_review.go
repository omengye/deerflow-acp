package eino

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/provider"
	"github.com/omengye/deerflow-acp/go-harness/internal/permissionreview"
	"google.golang.org/genai"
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
		info, err = legacyInfo(o.Definition())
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

// The legacy execution adapter still owns its in-flight I/O and reservations.
// Route its isolated ADK text request through the same attempt tracker.
func (m *toolMiddleware) withReview(ctx context.Context) context.Context {
	if m.budget == nil || m.io == nil {
		return ctx
	}
	return provider.WithReviewAttempt(ctx, func(ctx context.Context, text *provider.Text, name string, req provider.TextRequest) (provider.TextResult, error) {
		tracker := &trackedModel{inner: &maintenanceText{text: text}, modelName: name, budget: m.budget, io: m.io, sink: m.sink, permissionReview: true}
		input := []*schema.Message{schema.SystemMessage(req.System), schema.UserMessage(req.User)}
		answer, err := tracker.generateAttempt(ctx, input, model.WithMaxTokens(req.MaxOutputTokens))
		if err != nil {
			return provider.TextResult{}, err
		}
		if answer == nil || answer.Role != schema.Assistant || len(answer.ToolCalls) != 0 || answer.ResponseMeta == nil {
			return provider.TextResult{}, permissionreview.ErrReviewIncomplete
		}
		out := provider.TextResult{Text: answer.Content, Usage: skillUsage(answer.ResponseMeta.Usage)}
		switch answer.ResponseMeta.FinishReason {
		case "stop":
			out.Finish = genai.FinishReasonStop
		case "length":
			out.Finish = genai.FinishReasonMaxTokens
		}
		return out, nil
	})
}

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
