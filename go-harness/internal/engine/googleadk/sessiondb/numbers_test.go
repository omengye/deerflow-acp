package sessiondb

import (
	"encoding/json"
	"testing"
)

func TestCheckContentFunctionCallArgsIgnoresResponsesAndRejectsLargeCallInt(t *testing.T) {
	// >2^53 integer in FunctionResponse must be allowed (e.g. Snowflake/Twitter IDs).
	respOnly, _ := json.Marshal(map[string]any{
		"role": "user",
		"parts": []any{map[string]any{
			"functionResponse": map[string]any{
				"id":       "call-1",
				"name":     "lookup",
				"response": map[string]any{"tweet_id": json.Number("9007199254740993")},
			},
		}},
	})
	if !checkContentFunctionCallArgs(respOnly) {
		t.Fatal("FunctionResponse with >2^53 int should not be rejected")
	}

	// >2^53 integer in FunctionCall.Args must still be rejected.
	badCall, _ := json.Marshal(map[string]any{
		"role": "model",
		"parts": []any{map[string]any{
			"functionCall": map[string]any{
				"id":   "call-2",
				"name": "mcp_orders",
				"args": map[string]any{"order_id": json.Number("9007199254740993")},
			},
		}},
	})
	if checkContentFunctionCallArgs(badCall) {
		t.Fatal("FunctionCall.Args with >2^53 int must be rejected")
	}
}
