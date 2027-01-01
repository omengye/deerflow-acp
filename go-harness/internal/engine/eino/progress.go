package eino

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/internal/modelstream"
	"github.com/omengye/deerflow-acp/go-harness/internal/progress"
)

const progressStateKey = "deerflow_progress_v1"

type progressState = progress.State
type noProgressError = progress.Stalled

func failedToolObservation(text string) bool         { return progress.FailedObservation(text) }
func commandFingerprint(text string) string          { return progress.CommandFingerprint(text) }
func shouldStopWithoutProgress(s progressState) bool { return progress.ShouldStop(s) }

type progressGuard struct {
	adk.BaseChatModelAgentMiddleware
}

func loadProgress(ctx context.Context) (progressState, error) {
	var s progressState
	v, ok, err := adk.GetRunLocalValue(ctx, progressStateKey)
	if err != nil || !ok {
		return s, err
	}
	raw, ok := v.(string)
	if !ok {
		return s, errors.New("invalid progress checkpoint")
	}
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		return s, err
	}
	if len(s.Recent) > 20 {
		return s, errors.New("oversized progress checkpoint")
	}
	return s, nil
}

func (*progressGuard) BeforeModelRewriteState(ctx context.Context, state *adk.ChatModelAgentState, _ *adk.ModelContext) (context.Context, *adk.ChatModelAgentState, error) {
	s, err := loadProgress(ctx)
	if err != nil {
		return ctx, state, err
	}
	advanceProgress(&s, state.Messages)
	stop := shouldStopWithoutProgress(s)
	s.Warned = s.Warning != ""
	encoded, err := json.Marshal(s)
	if err == nil {
		err = adk.SetRunLocalValue(ctx, progressStateKey, string(encoded))
	}
	if err != nil {
		return ctx, state, err
	}
	if stop {
		return ctx, state, &noProgressError{}
	}
	return ctx, state, nil
}

func advanceProgress(s *progressState, messages []*schema.Message) {
	start := 0
	for i := len(messages) - 1; i >= 0; i-- {
		m := messages[i]
		if m != nil && m.Role == schema.Tool && m.ToolCallID == s.Last && s.Last != "" {
			start = i + 1
			break
		}
		if realRequest(m) {
			s.Request(messageText(m))
			start = i + 1
			break
		}
	}
	args := make(map[string]string)
	for _, m := range messages {
		if m == nil {
			continue
		}
		for _, call := range m.ToolCalls {
			var v any
			decoder := json.NewDecoder(strings.NewReader(call.Function.Arguments))
			decoder.UseNumber()
			if decoder.Decode(&v) == nil {
				b, _ := json.Marshal(v)
				args[call.ID] = string(b)
			}
		}
	}
	for _, m := range messages[start:] {
		if m == nil || m.Role != schema.Tool || m.ToolCallID == "" {
			continue
		}
		arguments, known := args[m.ToolCallID]
		s.Observe(m.ToolCallID, m.ToolName, arguments, m.Content, known, failedToolObservation(m.Content))
	}
}

func (*progressGuard) WrapModel(_ context.Context, inner model.BaseModel[*schema.Message], _ *adk.ModelContext) (model.BaseModel[*schema.Message], error) {
	return &progressModel{inner: inner, nativeEndpoint: true}, nil
}

type progressModel struct {
	inner          model.BaseModel[*schema.Message]
	nativeEndpoint bool
}

func progressInput(ctx context.Context, input []*schema.Message) ([]*schema.Message, error) {
	s, err := loadProgress(ctx)
	if err != nil || s.Warning == "" {
		return input, err
	}
	// Request-only hint: never replace the real active user message in history.
	return append(append([]*schema.Message(nil), input...), schema.UserMessage(s.Warning)), nil
}

func (m *progressModel) Generate(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	if m.nativeEndpoint {
		// Eino's synchronous endpoint has no Stream method implementation. The
		// terminal outputTokenModel still enforces streaming provider transport.
		input, err := progressInput(ctx, input)
		if err != nil {
			return nil, err
		}
		return m.inner.Generate(ctx, input, opts...)
	}
	return modelstream.Generate(ctx, m, input, opts...)
}
func (m *progressModel) Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	input, err := progressInput(ctx, input)
	if err != nil {
		return nil, err
	}
	return m.inner.Stream(ctx, input, opts...)
}
