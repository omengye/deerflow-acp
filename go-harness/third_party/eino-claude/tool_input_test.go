package claude

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/cloudwego/eino/schema"
)

func TestCompleteToolInputPreservesEmptyObject(t *testing.T) {
	for _, tc := range []struct{ input, want string }{{`,"input":{}`, "{}"}, {"", ""}} {
		var response anthropic.Message
		if err := json.Unmarshal([]byte(`{"role":"assistant","content":[{"type":"tool_use","id":"one","name":"inspect"`+tc.input+`}]}`), &response); err != nil {
			t.Fatal(err)
		}
		message, err := convOutputMessage(&response)
		if err != nil || len(message.ToolCalls) != 1 || message.ToolCalls[0].Function.Arguments != tc.want {
			t.Fatalf("input %q: message=%+v err=%v", tc.input, message, err)
		}
	}
}

func TestStreamedToolInputPreservesEmptyAndPartialArguments(t *testing.T) {
	for _, tc := range []struct {
		name   string
		input  string
		deltas []string
		stop   bool
		want   string
	}{
		{"empty", `,"input":{}`, nil, true, "{}"},
		{"empty fragments", `,"input":{}`, []string{""}, true, "{}"},
		{"repeated empty objects", `,"input":{}`, []string{"{}", "{}"}, true, "{}"},
		{"missing input", "", nil, true, ""},
		{"no block stop", `,"input":{}`, nil, false, ""},
		{"truncated", `,"input":{}`, []string{`{"path":`}, true, `{"path":`},
		{"nested empty object", `,"input":{}`, []string{`{"params":`, "{}", "}"}, true, `{"params":{}}`},
		{"malformed trailing fragment", `,"input":{}`, []string{"{}", "oops"}, true, "{}oops"},
		{"complete input at start", `,"input":{"path":"dir"}`, nil, true, `{"path":"dir"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events := []string{`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"one","name":"inspect"` + tc.input + `}}`}
			for _, delta := range tc.deltas {
				raw, _ := json.Marshal(delta)
				events = append(events, fmt.Sprintf(`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":%s}}`, raw))
			}
			if tc.stop {
				events = append(events, `{"type":"content_block_stop","index":2}`)
			}
			message := assembleClaudeEvents(t, events)
			if len(message.ToolCalls) != 1 || message.ToolCalls[0].ID != "one" || message.ToolCalls[0].Function.Arguments != tc.want {
				t.Fatalf("want arguments %q, tool calls=%+v", tc.want, message.ToolCalls)
			}
		})
	}
}

func TestStreamedToolInputsUseTheirOwnBlockStop(t *testing.T) {
	message := assembleClaudeEvents(t, []string{
		`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"one","name":"inspect","input":{}}}`,
		`{"type":"content_block_start","index":4,"content_block":{"type":"tool_use","id":"two","name":"read","input":{}}}`,
		`{"type":"content_block_delta","index":4,"delta":{"type":"input_json_delta","partial_json":"{\"path\":1}"}}`,
		`{"type":"content_block_stop","index":7}`,
		`{"type":"content_block_stop","index":2}`,
		`{"type":"content_block_stop","index":4}`,
	})
	if len(message.ToolCalls) != 2 || message.ToolCalls[0].Function.Arguments != "{}" || message.ToolCalls[1].Function.Arguments != `{"path":1}` {
		t.Fatalf("tool calls = %+v", message.ToolCalls)
	}
}

func assembleClaudeEvents(t *testing.T, events []string) *schema.Message {
	t.Helper()
	var chunks []*schema.Message
	ctx := &streamContext{}
	for _, raw := range events {
		var event anthropic.MessageStreamEventUnion
		if err := json.Unmarshal([]byte(raw), &event); err != nil {
			t.Fatal(err)
		}
		chunk, err := convStreamEvent(event, ctx)
		if err != nil {
			t.Fatal(err)
		}
		if chunk != nil {
			chunks = append(chunks, chunk)
		}
	}
	message, err := schema.ConcatMessages(chunks)
	if err != nil {
		t.Fatal(err)
	}
	return message
}
