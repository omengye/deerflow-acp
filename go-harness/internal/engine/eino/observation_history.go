package eino

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
)

const outcomeKey = "deerflow_tool_outcome_v1"

type observationHistory struct {
	adk.BaseChatModelAgentMiddleware
	sink *eventSink
}

// Called with the sink locked, only after the event has been acknowledged.
// Do not infer completion from text supplied by a tool or by the model.
func (s *eventSink) noteOutcome(e harness.RunEvent) {
	if e.ToolCallID == "" {
		return
	}
	var state string
	switch e.Kind {
	case "subagent_suspended", "background_wait_suspended":
		state = "waiting_input"
	case "subagent_end", "background_wait_end":
		state = "child boundary " + e.Status
	case "tool_end":
		if e.Status == "completed" {
			state = "tool completed"
		} else {
			state = "failed, effects uncertain"
			if e.Receipt != nil {
				switch e.Receipt.State {
				case harness.ReceiptNotExecuted, harness.ReceiptNoEffect, harness.ReceiptFailed:
					state = string(e.Receipt.State)
				}
				if e.Receipt.FailureCode == "steered" {
					state = "not executed (steered)"
				}
			}
		}
	default:
		return
	}
	for _, c := range e.Content {
		if c.Asset != nil && len(state) < 192 {
			state += " asset " + boundedEvidence(c.Asset.ID, 64)
		}
	}
	if s.outcomes == nil {
		s.outcomes = map[string]string{}
	}
	s.outcomes[e.ToolCallID] = state
}

func (h *observationHistory) BeforeModelRewriteState(ctx context.Context, state *adk.ChatModelAgentState, _ *adk.ModelContext) (context.Context, *adk.ChatModelAgentState, error) {
	next := *state
	messages := append([]*schema.Message(nil), state.Messages...)
	if h.sink != nil {
		h.sink.mu.Lock()
		for i := len(messages) - 1; i >= 0 && len(h.sink.outcomes) > 0; i-- {
			m := messages[i]
			if m == nil || m.Role != schema.Tool {
				continue
			}
			if outcome := h.sink.outcomes[m.ToolCallID]; outcome != "" {
				clone := copyExtra(m)
				clone.Extra[outcomeKey] = outcome
				messages[i] = clone
				delete(h.sink.outcomes, m.ToolCallID)
			}
		}
		h.sink.mu.Unlock()
	}
	messages, cleaned := batchObservations(messages)
	next.Messages = messages
	if cleaned {
		if err := adk.SendEvent(ctx, outputContextReplacement(messages, "old_observations_cleaned")); err != nil {
			return ctx, state, err
		}
	}
	return ctx, &next, nil
}

// Only interpret range metadata on recognized read results. A tool page
// ending at EOF may still omit an earlier part of the source.
func sourceExtent(name, text string) string {
	if name != "read_tool_output" && name != "read_file" {
		return "unknown"
	}
	var v struct {
		Offset       int64 `json:"offset"`
		Next         int64 `json:"nextOffset"`
		Total        int64 `json:"totalBytes"`
		EOF          bool  `json:"eof"`
		MigratedNext int64 `json:"next_offset"`
		Truncated    bool  `json:"truncated"`
		Start        int   `json:"startLine"`
		End          int   `json:"endLine"`
		Lines        int   `json:"totalLines"`
	}
	if !strings.HasPrefix(text, "{") || json.Unmarshal([]byte(text), &v) != nil {
		return "unknown"
	}
	switch {
	case name == "read_tool_output" && v.Total > 0 && v.Offset >= 0 && v.Next >= v.Offset && v.Next <= v.Total:
		return fmt.Sprintf("snapshot-bytes[%d,%d)/%d", v.Offset, v.Next, v.Total)
	case name == "read_file" && v.Start > 0 && v.End >= v.Start && v.End <= v.Lines:
		return fmt.Sprintf("lines%d-%d/%d", v.Start, v.End, v.Lines)
	case name == "read_file" && v.Offset >= 0 && v.MigratedNext > v.Offset:
		return fmt.Sprintf("bytes[%d,%d)/unknown", v.Offset, v.MigratedNext)
	case v.Truncated:
		return "partial"
	}
	return "unknown"
}
