package runtime

import (
	"encoding/json"

	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/background"
)

// Legacy workers hash the canonical message array, including all provider
// fields. Keep their codec confined to the compatibility path.
func legacyContinuationInput(raw json.RawMessage, prompt string) (*background.AgentInput, error) {
	var messages []*schema.Message
	if err := json.Unmarshal(raw, &messages); err != nil {
		return nil, err
	}
	filtered := make([]*schema.Message, 0, len(messages)+1)
	for _, message := range messages {
		if message == nil {
			return nil, harness.ErrExecutionConflict
		}
		if message.Role != schema.System {
			filtered = append(filtered, message)
		}
	}
	filtered = append(filtered, schema.UserMessage(prompt))
	data, err := json.Marshal(filtered)
	if err != nil {
		return nil, err
	}
	return &background.AgentInput{Messages: data, EnableStreaming: true}, nil
}
