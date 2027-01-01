package eino

import (
	"context"
	"errors"
	"strings"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/provider"
	"google.golang.org/genai"
)

// Keep the existing maintenance ledger and parent-run accounting boundary
// while the model call itself is exclusively ADK. Accept the instruction,
// any system budget advice and a single user payload, never tool binding.
type maintenanceText struct {
	text           *provider.Text
	responseSchema any
}

func skillUsage(u *schema.TokenUsage) *harness.Usage {
	if u == nil {
		return nil
	}
	return &harness.Usage{InputTokens: int64(u.PromptTokens), OutputTokens: int64(u.CompletionTokens), TotalTokens: int64(u.TotalTokens)}
}

// Only the legacy Eino middleware still owns a trackedModel. ADK skill
// management receives its parent budget from guard.WithSkillReview.
func withLegacySkillReview(ctx context.Context, budget *runBudget, io *runIO, sink *eventSink) context.Context {
	return provider.WithSkillReview(ctx, func(ctx context.Context, text *provider.Text, name string, req provider.TextRequest) (provider.TextResult, error) {
		legacy := &maintenanceText{text: text, responseSchema: req.JSONSchema}
		reviewer := &trackedModel{inner: legacy, budget: budget, io: io, sink: sink, modelName: name}
		answer, err := reviewer.Generate(ctx, []*schema.Message{schema.SystemMessage(req.System), schema.UserMessage(req.User)}, model.WithMaxTokens(req.MaxOutputTokens))
		if err != nil {
			return provider.TextResult{}, err
		}
		if answer == nil || answer.ResponseMeta == nil || len(answer.ToolCalls) != 0 {
			return provider.TextResult{}, provider.ErrMissingTerminal
		}
		return provider.TextResult{Text: answer.Content, Finish: genai.FinishReason(answer.ResponseMeta.FinishReason), Usage: skillUsage(answer.ResponseMeta.Usage)}, nil
	})
}

func (m *maintenanceText) Generate(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	cfg := model.GetCommonOptions(&model.Options{}, opts...)
	if len(input) == 0 || input[len(input)-1] == nil || input[len(input)-1].Role != schema.User ||
		len(cfg.Tools) != 0 || len(cfg.DeferredTools) != 0 || cfg.ToolChoice != nil || cfg.MaxTokens == nil {
		return nil, errors.New("maintenance models require a bounded, tool-free text request")
	}
	instructions := make([]string, 0, len(input)-1)
	for _, msg := range input[:len(input)-1] {
		if msg == nil || msg.Role != schema.System {
			return nil, errors.New("maintenance model cannot inherit a conversation")
		}
		instructions = append(instructions, msg.Content)
	}
	reply, err := m.text.Generate(ctx, provider.TextRequest{System: strings.Join(instructions, "\n"), User: input[len(input)-1].Content, MaxOutputTokens: *cfg.MaxTokens, JSONSchema: m.responseSchema})
	if err != nil {
		return nil, err
	}
	answer := schema.AssistantMessage(reply.Text, nil)
	meta := &schema.ResponseMeta{}
	switch reply.Finish {
	case genai.FinishReasonStop:
		meta.FinishReason = "stop"
	case genai.FinishReasonMaxTokens:
		meta.FinishReason = "length"
	case genai.FinishReasonSafety:
		meta.FinishReason = "content_filter"
	default:
		meta.FinishReason = "unknown"
	}
	if u := reply.Usage; u != nil {
		meta.Usage = &schema.TokenUsage{PromptTokens: int(u.InputTokens), CompletionTokens: int(u.OutputTokens), TotalTokens: int(u.TotalTokens),
			PromptTokenDetails:      schema.PromptTokenDetails{CachedTokens: int(u.CachedTokens)},
			CompletionTokensDetails: schema.CompletionTokensDetails{ReasoningTokens: int(u.ReasoningTokens)}}
	}
	answer.ResponseMeta = meta
	return answer, nil
}

func (m *maintenanceText) Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	// ADK drains the stream before producing its complete response and
	// includes the usage tail. Send that snapshot once to the legacy ledger.
	answer, err := m.Generate(ctx, input, opts...)
	if err != nil {
		return nil, err
	}
	return schema.StreamReaderFromArray([]*schema.Message{answer}), nil
}
