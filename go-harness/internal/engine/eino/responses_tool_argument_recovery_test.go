package eino

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/cloudwego/eino/components/tool"
	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestResponsesCompletedToolGroupRecovery(t *testing.T) {
	function := func(itemID, callID, name, args string) map[string]any {
		return map[string]any{"type": "function_call", "id": itemID, "call_id": callID, "name": name, "arguments": args, "status": "completed"}
	}
	for _, tc := range []struct {
		name, callID, toolName string
		recoverable, probe     bool
	}{
		{"malformed-arguments", "call_bad", "read_workspace", true, false},
		{"standalone-probe", "call_bad", "read_workspace", false, true},
		{"duplicate-id", "call_sibling", "read_workspace", false, false},
		{"missing-id", "", "read_workspace", false, false},
		{"missing-name", "call_bad", "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			target := &recordingTool{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Input []struct {
						Type   string `json:"type"`
						CallID string `json:"call_id"`
					} `json:"input"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
					http.Error(w, "invalid fixture request", http.StatusBadRequest)
					return
				}
				var correctedResult bool
				for _, item := range body.Input {
					if item.CallID == "call_sibling" || item.CallID == "call_bad" {
						t.Errorf("discarded call %s leaked into Responses input", item.CallID)
					}
					if item.Type == "function_call_output" && item.CallID == "call_new" {
						correctedResult = true
					}
				}
				var output []any
				switch requests.Add(1) {
				case 1:
					output = []any{
						function("fc_sibling", "call_sibling", "read_workspace", "{}"),
						function("fc_bad", tc.callID, tc.toolName, `{"value":"unfinished"`),
					}
				case 2:
					if !tc.recoverable || target.calls.Load() != 0 {
						t.Error("unexpected retry or premature tool dispatch")
					}
					output = []any{function("fc_new", "call_new", "read_workspace", `{"value":"corrected"}`)}
				case 3:
					if !correctedResult || target.calls.Load() != 1 {
						t.Error("missing corrected tool execution or result")
					}
					output = []any{map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "done"}}}}
				default:
					t.Error("unexpected extra Responses request")
					http.Error(w, "extra request", http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				writeIntegrationResponseEvent(w, map[string]any{"type": "response.completed", "response": map[string]any{
					"object": "response", "status": "completed", "output": output,
					"usage": map[string]int{"input_tokens": 50, "output_tokens": 8, "total_tokens": 58},
				}})
			}))
			defer server.Close()
			config := Config{
				Provider: "openai", Model: "fixture", API: harness.ModelAPIResponses, BaseURL: server.URL + "/v1", APIKey: "fixture",
				Budget: harness.BudgetLimits{MaxOutputTokens: 64, MaxModelCalls: 3}, Tools: []tool.BaseTool{target},
			}
			if tc.probe {
				if err := ProbeModelWithConfig(t.Context(), config); !errors.Is(err, harness.ErrModelResponseInvalid) || requests.Load() != 1 {
					t.Fatalf("standalone probe: err=%v requests=%d", err, requests.Load())
				}
				return
			}
			engine := newTestEngine(t, config)
			result, err := engine.Run(context.Background(), request(tc.name), nil, allowTool)
			if tc.recoverable {
				if err != nil || result.StopReason != "end_turn" || requests.Load() != 3 || target.calls.Load() != 1 {
					t.Fatalf("result=%+v err=%v requests=%d executions=%d", result, err, requests.Load(), target.calls.Load())
				}
			} else if !errors.Is(err, harness.ErrModelResponseInvalid) || requests.Load() != 1 || target.calls.Load() != 0 {
				t.Fatalf("invalid identity: err=%v requests=%d executions=%d", err, requests.Load(), target.calls.Load())
			}
		})
	}
}
