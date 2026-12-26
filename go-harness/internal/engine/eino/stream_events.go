package eino

import (
	"io"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/openai/openai-go/v3/responses"
)

// Eino has no OnClose hook. A filtered pulse lets an idle provider notice
// reader closure. Join the sender before closing the writer, even on error.
func modelClosePulse[T any](writer *schema.StreamWriter[T], cancel func()) func() {
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				var zero T
				if writer.Send(zero, nil) {
					cancel()
					return
				}
			}
		}
	}()
	return func() { close(stop); <-done }
}

func filterModelPulse(msg *schema.Message) (*schema.Message, error) {
	if msg == nil {
		return nil, schema.ErrNoValue
	}
	return msg, nil
}

func relayProviderStream(source *schema.StreamReader[*schema.Message], cancel func()) *schema.StreamReader[*schema.Message] {
	relayed := relayMappedStream(source, func() {}, nil, nil, nil, cancel)
	return schema.StreamReaderWithConvert(relayed, filterModelPulse)
}

// The Chat SDK assembles framing but preserves incremental arguments. Drain
// after stopping, never allowing a queued finish fragment to complete a call.
func (s *modelStream) chatStream(source *schema.StreamReader[*schema.Message]) *schema.StreamReader[*schema.Message] {
	stopped := false
	return schema.StreamReaderWithConvert(source, func(msg *schema.Message) (*schema.Message, error) {
		if stopped {
			return nil, schema.ErrNoValue
		}
		if effectiveMessage(msg) {
			s.progress()
		}
		if msg == nil {
			return nil, nil
		}
		var err error
		if s.policy.toolGuard {
			err = s.repeats.calls(msg.ToolCalls)
		}
		if err == nil && s.policy.reasonGuard {
			err = s.repeats.reason(msg.ReasoningContent)
		}
		if err != nil {
			stopped = true
			s.finish(err)
			return nil, err
		}
		return msg, nil
	}, schema.WithOnEOF(func() (any, error) {
		if !stopped {
			if err := s.repeats.finish(); err != nil {
				return nil, err
			}
		}
		return nil, io.EOF
	}))
}

func (s *modelStream) responsesEvent(event *responses.ResponseStreamEventUnion) error {
	switch event.Type {
	case "response.output_text.delta", "response.refusal.delta":
		if event.Delta != "" {
			s.progress()
		}
	case "response.reasoning_summary_text.delta":
		if event.Delta != "" {
			s.progress()
		}
		if s.policy.reasonGuard {
			return s.repeats.reason(event.Delta)
		}
	case "response.output_item.added":
		if event.Item.Type == "function_call" {
			s.progress()
		}
	case "response.function_call_arguments.delta":
		if event.Delta != "" {
			s.progress()
		}
		if s.policy.toolGuard {
			return s.repeats.tool(int(event.OutputIndex), event.ItemID, event.Delta)
		}
	case "response.function_call_arguments.done":
		if event.Arguments != "" {
			s.progress()
		}
		if s.policy.toolGuard {
			var final streamRepeats
			if err := final.tool(0, "", event.Arguments); err != nil {
				return err
			}
			return final.finish()
		}
	case "response.completed", "response.incomplete", "response.failed":
		if event.Response.JSON.Usage.Valid() {
			s.attempt.output.Store(true)
			if event.Response.Usage.InputTokensDetails.JSON.CachedTokens.Valid() {
				s.attempt.reportCache(event.Response.Usage.InputTokensDetails.CachedTokens)
			}
		}
	}
	return nil
}

func (s *modelStream) responsesFinal(msg *schema.Message) error {
	if effectiveMessage(msg) {
		s.progress()
	}
	if err := s.repeats.finish(); err != nil {
		return err
	}
	if s.policy.toolGuard {
		var final streamRepeats
		if err := final.calls(msg.ToolCalls); err != nil {
			return err
		}
		return final.finish()
	}
	return nil
}
