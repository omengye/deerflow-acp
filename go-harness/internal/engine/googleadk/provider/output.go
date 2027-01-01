package provider

import (
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

// Output projects one ordered Runner.Run sequence. A non-partial ADK event
// repeats the streamed content and can also carry a previously unseen suffix.
// Keep the two streams separate, since reasoning may disappear from the final
// snapshot and agents on parallel branches can interleave their deltas.
type Output struct {
	pending map[streamID]*streams
}

type streamID struct{ invocation, branch, author string }
type streams struct{ text, thought strings.Builder }

// Events returns public model deltas and per-call usage only. The caller sets
// session/run IDs and sequences. Consume returned usage even on a failed turn.
func (out *Output) Events(e *session.Event) ([]harness.RunEvent, error) {
	if e == nil || e.Author == "user" || (e.Content != nil && e.Content.Role != string(genai.RoleModel) && e.Content.Role != "") {
		return nil, nil
	}
	var events []harness.RunEvent
	id := streamID{e.InvocationID, e.Branch, e.Author}
	prior := out.pending[id]
	if e.Partial && prior == nil {
		if out.pending == nil {
			out.pending = make(map[streamID]*streams)
		}
		prior = &streams{}
		out.pending[id] = prior
	}
	if !e.Partial {
		delete(out.pending, id)
	}
	var text, thought string
	if prior != nil && !e.Partial {
		text, thought = prior.text.String(), prior.thought.String()
	}
	if e.Content != nil {
		for _, p := range e.Content.Parts {
			if p == nil || p.Text == "" || p.FunctionCall != nil || p.FunctionResponse != nil {
				continue
			}
			kind, prefix := "text_delta", &text
			if p.Thought {
				kind, prefix = "reasoning_delta", &thought
			}
			delta := p.Text
			if e.Partial {
				if p.Thought {
					prior.thought.WriteString(delta)
				} else {
					prior.text.WriteString(delta)
				}
			} else if *prefix != "" {
				// A provider can revise its snapshot. Never append a second,
				// contradictory answer to text the user has already seen.
				if strings.HasPrefix(*prefix, delta) {
					*prefix = (*prefix)[len(delta):]
					continue
				}
				if !strings.HasPrefix(delta, *prefix) {
					continue
				}
				delta = delta[len(*prefix):]
				*prefix = ""
			}
			events = append(events, harness.RunEvent{Kind: kind, AgentName: e.Author, Text: delta})
		}
	}
	if u := e.UsageMetadata; u != nil && !e.Partial {
		if usage := modelUsage(u); usage != nil {
			// Public event totals follow the durable ledger. Keep raw
			// auxiliary counters intact for their own validation policy.
			usage.TotalTokens = max(usage.TotalTokens, usage.InputTokens+usage.OutputTokens)
			events = append(events, harness.RunEvent{Kind: "usage", Usage: usage})
		}
	}
	if e.ErrorCode != "" || e.Interrupted {
		return events, harness.ErrModelResponseInvalid
	}
	switch e.FinishReason {
	case genai.FinishReasonMaxTokens:
		events = append(events, harness.RunEvent{Kind: "output_limit", Text: "The model reached its output token limit."})
	case "", genai.FinishReasonUnspecified, genai.FinishReasonStop, genai.FinishReasonSafety:
	default:
		return events, harness.ErrModelResponseInvalid
	}
	return events, nil
}

func modelUsage(u *genai.GenerateContentResponseUsageMetadata) *harness.Usage {
	if u == nil {
		return nil
	}
	usage := &harness.Usage{
		InputTokens: int64(u.PromptTokenCount),
		// ADK removes thoughts from CandidatesTokenCount. The host
		// reports them as a subset of all billed output tokens.
		OutputTokens:    int64(u.CandidatesTokenCount) + int64(u.ThoughtsTokenCount),
		ReasoningTokens: int64(u.ThoughtsTokenCount),
		CachedTokens:    int64(u.CachedContentTokenCount),
		TotalTokens:     int64(u.TotalTokenCount),
	}
	if usage.TotalTokens == 0 {
		usage.TotalTokens = usage.InputTokens + usage.OutputTokens
	}
	if usage.TotalTokens <= 0 {
		return nil
	}
	return usage
}
