package eino

import (
	"context"

	"github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/modelstream"
)

// outputTokenModel is the last boundary before provider I/O, after every host,
// role and context-window reservation. All callers keep using WithMaxTokens as
// the single provider-neutral cap, including probes and maintenance workers.
// Generate also uses streaming transport; no provider may opt into a separate
// non-streaming endpoint for synchronous auxiliary calls.
type outputTokenModel struct {
	inner     model.ToolCallingChatModel
	policy    *streamPolicy
	route     cacheRoute
	provider  string
	parameter harness.OutputTokenParameter
	responses bool
}

func (m *outputTokenModel) options(opts []model.Option) []model.Option {
	if m.responses || m.provider == "injected" {
		return opts
	}
	common := model.GetCommonOptions(nil, opts...)
	if common.MaxTokens == nil {
		return opts
	}
	result := append([]model.Option(nil), opts...)
	cap := *common.MaxTokens
	if m.parameter == harness.OutputTokensCompletion {
		// Keep only one wire cap while preserving unrelated model options.
		result = nil
		for _, opt := range opts {
			if model.GetCommonOptions(nil, opt).MaxTokens == nil {
				result = append(result, opt)
			}
		}
	} else {
		cap = 0
	}
	result = append(result, openai.WithMaxCompletionTokens(cap))
	return result
}

func (m *outputTokenModel) Generate(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	return modelstream.Generate(ctx, m, input, opts...)
}

func (m *outputTokenModel) Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	if !m.responses && (m.provider == "" || m.provider == "openai" || m.provider == "openai-compatible") {
		input = openAIToolImageMessages(input)
	}
	var monitor *modelStream
	tracked := attemptFrom(ctx)
	if m.policy != nil {
		a := tracked
		if a == nil {
			a = &modelAttempt{number: 1}
		}
		monitor = &modelStream{attempt: a, policy: *m.policy}
		ctx = context.WithValue(ctx, modelStreamKey{}, monitor)
		if !m.responses && stablePromptEnabled() {
			a.route = m.route
			opts = append(append([]model.Option(nil), opts...), openai.WithRequestPayloadModifier(a.chatPayload))
		}
	}
	stream, err := m.inner.Stream(ctx, input, m.options(opts)...)
	if stream == nil {
		err = rejectedRateLimitRequest(err)
	} else if err == nil {
		if monitor != nil && !m.responses {
			stream = monitor.chatStream(stream)
		}
		stream, err = primeModelStream(stream)
		if err == nil && monitor != nil {
			cancelRead := func() { monitor.finish(context.Canceled) }
			if tracked != nil {
				tracked.cancelRead = cancelRead
			} else if !m.responses {
				stream = relayProviderStream(stream, cancelRead)
			}
		}
	}
	return stream, classifyModelToolsCompatibilityError(classifyModelContextError(err))
}

func (m *outputTokenModel) WithTools(tools []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	inner, err := m.inner.WithTools(tools)
	if err != nil {
		return nil, err
	}
	copy := *m
	copy.inner = inner
	return &copy, nil
}

// Advertise the injected adapter's replay requirements through the SDK wrapper.
func (m *outputTokenModel) RequiresThinkingSignature() bool {
	signed, ok := m.inner.(interface{ RequiresThinkingSignature() bool })
	return m.provider == "injected" && ok && signed.RequiresThinkingSignature()
}

func (m *outputTokenModel) GetType() string {
	if typed, ok := m.inner.(interface{ GetType() string }); ok {
		return typed.GetType()
	}
	return m.provider
}

func (m *outputTokenModel) IsCallbacksEnabled() bool {
	if callbacks, ok := m.inner.(interface{ IsCallbacksEnabled() bool }); ok {
		return callbacks.IsCallbacksEnabled()
	}
	return false
}
