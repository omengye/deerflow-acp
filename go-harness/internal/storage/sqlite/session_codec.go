package sqlite

import (
	"fmt"
	"strings"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
)

// DecodeSessionEvent uses the same registered-type codec as the native store.
func DecodeSessionEvent(data []byte) (*adk.SessionEvent[*schema.Message], error) {
	var event adk.SessionEvent[*schema.Message]
	err := (&canonicalEventSerializer{}).Unmarshal(data, &event)
	return &event, err
}

func EncodeSessionEvent(event *adk.SessionEvent[*schema.Message]) ([]byte, error) {
	if err := validateSessionWrite(event); err != nil {
		return nil, err
	}
	return (&canonicalEventSerializer{}).Marshal(event)
}

// The runner validates its own events. Branch operations also write directly
// in a transaction, so check the indexed kind against the payload on both paths.
func validateSessionWrite(e *adk.SessionEvent[*schema.Message]) error {
	if e == nil || e.EventID == "" {
		return adk.ErrInvalidEventID
	}
	var count int
	for _, present := range [...]bool{
		e.Message != nil, e.MessageStreamIncomplete != nil, e.MessagesReplaced != nil,
		e.MessageUpdated != nil, e.MessageInserted != nil, e.MessagesDeleted != nil,
		e.Rollback != nil, e.Lifecycle != nil, e.Error != nil, e.Span != nil,
		e.Cancel != nil, e.Interrupt != nil, e.Extension != nil,
	} {
		if present {
			count++
		}
	}
	if count != 1 {
		return fmt.Errorf("sqlite: event %q requires exactly one payload", e.EventID)
	}
	if e.Span != nil && e.Span.StartedAt.IsZero() && e.Span.EndedAt.IsZero() {
		return fmt.Errorf("sqlite: missing timestamps on span %q", e.EventID)
	}
	var valid bool
	switch e.Kind {
	case adk.SessionEventMessage:
		valid = e.Message != nil
	case adk.SessionEventMessageStreamIncomplete:
		valid = e.MessageStreamIncomplete != nil && e.MessageStreamIncomplete.Message != nil
	case adk.SessionEventMessagesReplaced:
		valid = e.MessagesReplaced != nil && *e.MessagesReplaced != nil
		if valid {
			for _, m := range *e.MessagesReplaced {
				if m == nil {
					return fmt.Errorf("sqlite: nil message in replacement %q", e.EventID)
				}
			}
		}
	case adk.SessionEventMessageUpdated:
		valid = e.MessageUpdated != nil && e.MessageUpdated.MessageID != "" && e.MessageUpdated.Message != nil
		if valid {
			id := adk.GetMessageID(e.MessageUpdated.Message)
			valid = id == "" || id == e.MessageUpdated.MessageID
		}
	case adk.SessionEventMessageInserted:
		valid = e.MessageInserted != nil && e.MessageInserted.Message != nil
	case adk.SessionEventMessagesDeleted:
		valid = e.MessagesDeleted != nil && len(e.MessagesDeleted.MessageIDs) > 0
		if valid {
			seen := make(map[string]bool, len(e.MessagesDeleted.MessageIDs))
			for _, id := range e.MessagesDeleted.MessageIDs {
				if id == "" || seen[id] {
					return fmt.Errorf("sqlite: empty or repeated message ID in deletion %q", e.EventID)
				}
				seen[id] = true
			}
		}
	case adk.SessionEventRollback:
		valid = e.Rollback != nil && e.Rollback.ToEventID != "" && e.Rollback.FromEventID != ""
	case adk.SessionEventSessionStatusRunning:
		valid = e.Lifecycle != nil && e.Lifecycle.State == adk.SessionRunStateRunning
	case adk.SessionEventSessionStatusIdle:
		valid = e.Lifecycle != nil && e.Lifecycle.State == adk.SessionRunStateIdle
	case adk.SessionEventSessionError:
		valid = e.Error != nil
	case adk.SessionEventSpanModelRequestStart, adk.SessionEventSpanModelRequestEnd:
		valid = e.Span != nil && e.Span.Kind == adk.SpanKindModel && e.Span.Model != nil && e.Span.Tool == nil &&
			e.Span.EndedAt.IsZero() == (e.Kind == adk.SessionEventSpanModelRequestStart)
	case adk.SessionEventSpanToolCallStart, adk.SessionEventSpanToolCallEnd:
		valid = e.Span != nil && e.Span.Kind == adk.SpanKindTool && e.Span.Tool != nil && e.Span.Model == nil &&
			e.Span.EndedAt.IsZero() == (e.Kind == adk.SessionEventSpanToolCallStart)
	case adk.SessionEventCancel:
		valid = e.Cancel != nil
	case adk.SessionEventInterrupt:
		valid = e.Interrupt != nil
	default:
		valid = e.Extension != nil && strings.HasPrefix(string(e.Kind), adk.SessionEventExtensionPrefix)
	}
	if !valid {
		return fmt.Errorf("sqlite: invalid payload for event %q of kind %q", e.EventID, e.Kind)
	}
	return nil
}
