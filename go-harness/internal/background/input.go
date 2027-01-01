package background

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	bt "github.com/omengye/deerflow-acp/go-harness/internal/task"
)

// AgentInput retains the hash of the original submission. Messages is the
// ordered JSON array of host-owned conversation messages.
type AgentInput struct {
	Messages        json.RawMessage
	EnableStreaming bool
}

func TextInput(text string) *AgentInput {
	data, _ := json.Marshal([]struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	}{{"user", text}})
	return &AgentInput{Messages: data, EnableStreaming: true}
}

// This key is part of the original task identity and must also match after restart.
const subagentKey = "eino.dev/subagent"

type agentPayload struct {
	Version int        `json:"version"`
	Name    string     `json:"subagent_name"`
	Input   AgentInput `json:"input"`
	Child   string     `json:"child_session_id"`
}

func (s *Service) submitAgent(ctx context.Context, b Binding, in *AgentInput, description string) (*bt.Task, error) {
	if in == nil {
		return nil, harness.ErrInvalidInput
	}
	payload, err := json.Marshal(agentPayload{Version: 5, Name: b.AgentVersion, Input: *in, Child: b.ChildSessionID})
	if err != nil {
		return nil, err
	}
	spec := bt.Spec{ID: b.TaskID, ExecutorKey: subagentKey, Kind: "subagent", Payload: payload, Description: description, SessionID: b.ParentSessionID, NotifySession: true}
	if err = s.validateAgent(spec, b); err != nil {
		return nil, err
	}
	return s.submitTask(ctx, spec)
}

func (s *Service) validateAgent(spec bt.Spec, b Binding) error {
	var p agentPayload
	if spec.Kind != "subagent" || json.Unmarshal(spec.Payload, &p) != nil || p.Child == "" || len(p.Child) > 1024 || p.Child != b.ChildSessionID || p.Name != b.AgentVersion || !slices.Contains(s.config.AgentNames, p.Name) {
		return harness.ErrInvalidInput
	}
	if p.Version == 4 {
		return validateLegacyPayload(spec)
	}
	var messages []map[string]json.RawMessage
	if p.Version != 5 || json.Unmarshal(p.Input.Messages, &messages) != nil || len(messages) == 0 {
		return harness.ErrInvalidInput
	}
	for _, m := range messages {
		if m == nil {
			return harness.ErrInvalidInput
		}
	}
	return nil
}
