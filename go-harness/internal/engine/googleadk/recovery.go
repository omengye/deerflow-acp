package googleadk

import (
	"context"
	"iter"
	"time"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

const stoppedToolInstruction = `Earlier turns contain stopped or failed tool calls. Read their receipts. An interrupted call may have had partial effects. Never automatically replay it or assume it succeeded. Check the actual state with read-only tools before continuing the user's current request. Ask for missing decisions, never for certification of execution facts. A reply to a question is not tool permission.`

const interruptedToolMessage = "Interrupted. No final result recorded. Check actual state before retrying."

// stoppedRecoverySessions wraps session.Service.Get in-memory so ADK's
// ContentsRequestProcessor sees synthetic interrupted FunctionResponse events
// BEFORE its dropOrphanedFunctionCalls pass deletes orphaned calls. Never
// modifies persisted SQLite history.
type stoppedRecoverySessions struct {
	session.Service
}

func (s stoppedRecoverySessions) Get(ctx context.Context, req *session.GetRequest) (*session.GetResponse, error) {
	resp, err := s.Service.Get(ctx, req)
	if err != nil || resp == nil || resp.Session == nil {
		return resp, err
	}
	return &session.GetResponse{Session: stoppedRecoverySession{Session: resp.Session}}, nil
}

func (s stoppedRecoverySessions) AppendEvent(ctx context.Context, cur session.Session, event *session.Event) error {
	if wrapped, ok := cur.(stoppedRecoverySession); ok {
		cur = wrapped.Session
	}
	return s.Service.AppendEvent(ctx, cur, event)
}

type stoppedRecoverySession struct {
	session.Session
}

func (s stoppedRecoverySession) Events() session.Events {
	base := s.Session.Events()
	if base == nil {
		return nil
	}
	return stoppedRecoveryEvents(base)
}

type sliceEvents []*session.Event

func (e sliceEvents) All() iter.Seq[*session.Event] {
	return func(yield func(*session.Event) bool) {
		for _, ev := range e {
			if !yield(ev) {
				return
			}
		}
	}
}
func (e sliceEvents) Len() int                { return len(e) }
func (e sliceEvents) At(i int) *session.Event { return e[i] }

func stoppedRecoveryEvents(base session.Events) session.Events {
	raw := make([]*session.Event, 0, base.Len())
	for ev := range base.All() {
		raw = append(raw, ev)
	}
	// Collect all existing FunctionResponse IDs across the session.
	answered := make(map[string]bool)
	for _, ev := range raw {
		if ev == nil || ev.Content == nil {
			continue
		}
		for _, p := range ev.Content.Parts {
			if p != nil && p.FunctionResponse != nil && p.FunctionResponse.ID != "" {
				answered[p.FunctionResponse.ID] = true
			}
		}
	}
	// Inject synthetic FunctionResponse events immediately after any event
	// containing orphaned FunctionCall parts, keeping them paired in-memory
	// so ADK preserves the calls and tells the model they were interrupted.
	var out []*session.Event
	changed := false
	for _, ev := range raw {
		out = append(out, ev)
		if ev == nil || ev.Partial || ev.Content == nil || ev.Content.Role != genai.RoleModel {
			continue
		}
		var synthParts []*genai.Part
		for _, p := range ev.Content.Parts {
			if p == nil || p.FunctionCall == nil || p.FunctionCall.ID == "" || answered[p.FunctionCall.ID] {
				continue
			}
			fc := p.FunctionCall
			answered[fc.ID] = true
			synthParts = append(synthParts, &genai.Part{
				FunctionResponse: &genai.FunctionResponse{
					ID:       fc.ID,
					Name:     fc.Name,
					Response: map[string]any{"error": interruptedToolMessage},
				},
			})
		}
		if len(synthParts) > 0 {
			changed = true
			synth := &session.Event{
				ID:           "stopped-recovery-" + ev.ID,
				Timestamp:    ev.Timestamp.Add(time.Nanosecond),
				InvocationID: ev.InvocationID,
				Author:       ev.Author,
				Branch:       ev.Branch,
				LLMResponse: model.LLMResponse{
					Content: &genai.Content{
						Role:  genai.RoleUser,
						Parts: synthParts,
					},
				},
			}
			out = append(out, synth)
		}
	}
	if !changed {
		return base
	}
	return sliceEvents(out)
}

// Only the runtime can mark an interrupted session. Close orphaned calls in
// the outgoing request, never in durable ADK history or the receipt ledger.
// The most recent user message separates prior work from the active turn.
func closeStoppedCalls(_ agent.Context, req *model.LLMRequest) (*model.LLMResponse, error) {
	boundary := -1
	for i, c := range req.Contents {
		if c == nil || c.Role != genai.RoleUser {
			continue
		}
		for _, p := range c.Parts {
			if p != nil && p.FunctionResponse == nil {
				boundary = i
				break
			}
		}
	}
	if boundary <= 0 {
		return nil, nil
	}
	var out []*genai.Content
	copied := 0
	for i := 0; i < boundary; i++ {
		c := req.Contents[i]
		if c == nil || c.Role != genai.RoleModel {
			continue
		}
		end := i + 1
		seen := map[string]bool{}
		for end < boundary {
			next := req.Contents[end]
			if next == nil || len(next.Parts) == 0 || next.Parts[0] == nil || next.Parts[0].FunctionResponse == nil {
				break
			}
			for _, p := range next.Parts {
				if p != nil && p.FunctionResponse != nil {
					seen[p.FunctionResponse.ID] = true
				}
			}
			end++
		}
		for _, p := range c.Parts {
			if p == nil || p.FunctionCall == nil {
				continue
			}
			fc := p.FunctionCall
			if fc.ID == "" || seen[fc.ID] {
				continue
			}
			out = append(out, req.Contents[copied:i+1]...)
			copied = i + 1
			missing := &genai.FunctionResponse{ID: fc.ID, Name: fc.Name, Response: map[string]any{"error": interruptedToolMessage}}
			out = append(out, &genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{{FunctionResponse: missing}}})
			seen[fc.ID] = true
		}
		i = end - 1
	}
	if out != nil {
		req.Contents = append(out, req.Contents[copied:]...)
	}
	return nil, nil
}
