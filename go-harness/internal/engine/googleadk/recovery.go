package googleadk

import (
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

const stoppedToolInstruction = `Earlier turns contain stopped or failed tool calls. Read their receipts. An interrupted call may have had partial effects. Never automatically replay it or assume it succeeded. Check the actual state with read-only tools before continuing the user's current request. Ask for missing decisions, never for certification of execution facts. A reply to a question is not tool permission.`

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
			missing := &genai.FunctionResponse{ID: fc.ID, Name: fc.Name, Response: map[string]any{"error": "Interrupted. No final result recorded. Check actual state before retrying."}}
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
