package provider

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

func TestToolArgumentNumberRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		raw   string
		valid bool
	}{
		{`{"order_id":9007199254740993}`, false},
		{`{"orders":[{"id":9.007199254740993e15}]}`, false},
		{`{"order_id":"9007199254740993","value":1.200e4}`, true},
		{`{"items":[{"v":1e-400000000}]}`, false},
	} {
		var args map[string]any
		if err := json.Unmarshal([]byte(tc.raw), &args); err != nil {
			t.Fatal(err)
		}
		calls := []*genai.FunctionCall{{ID: "call", Name: "mcp_orders", Args: args}}
		for _, api := range []string{"chat", "responses", "responses-done"} {
			a := &attempt{}
			var err error
			switch api {
			case "chat":
				fmt.Fprintf(&a.raw, `{"choices":[{"message":{"tool_calls":[{"id":"call","type":"function","function":{"name":"mcp_orders","arguments":%q}}]}}]}`, tc.raw)
				err = a.checkChat(calls)
			case "responses":
				fmt.Fprintf(&a.raw, `{"output":[{"type":"function_call","call_id":"call","name":"mcp_orders","arguments":%q}]}`, tc.raw)
				a.history.prefix = sha256.New()
				err = a.checkResponses(calls, &model.LLMResponse{})
			case "responses-done":
				a.stream = true
				fmt.Fprintf(&a.raw, "data: "+`{"type":"response.function_call_arguments.done","arguments":%q}`+"\n\n", tc.raw)
				a.raw.WriteString("data: " + `{"type":"response.completed","response":{"output":[]}}` + "\n\n")
				a.history.prefix = sha256.New()
				err = a.checkResponses(nil, &model.LLMResponse{})
			}
			if tc.valid && err != nil || !tc.valid && !errors.Is(err, ErrInvalidToolCall) {
				t.Errorf("%s %s: %v", api, tc.raw, err)
			}
		}
	}
}
