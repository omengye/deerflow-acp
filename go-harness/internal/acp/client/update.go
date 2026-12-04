package client

import (
	"encoding/json"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

// The ACP content field is a tagged union: message chunks have one content
// block; tool activity has a list of content, diff, or terminal items.
type Update struct {
	SessionUpdate string          `json:"sessionUpdate"`
	Title         string          `json:"title"`
	Status        string          `json:"status"`
	Content       harness.Content `json:"-"`
	ToolContent   []struct {
		Content harness.Content `json:"content"`
	} `json:"-"`
}

func DecodeUpdate(raw json.RawMessage) (Update, error) {
	var frame struct {
		Update
		Body json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(raw, &frame); err != nil {
		return Update{}, err
	}
	if len(frame.Body) != 0 {
		var err error
		switch frame.SessionUpdate {
		case "agent_message_chunk", "agent_thought_chunk", "user_message_chunk":
			err = json.Unmarshal(frame.Body, &frame.Content)
		case "tool_call", "tool_call_update":
			err = json.Unmarshal(frame.Body, &frame.ToolContent)
		}
		if err != nil {
			return Update{}, err
		}
	}
	return frame.Update, nil
}
