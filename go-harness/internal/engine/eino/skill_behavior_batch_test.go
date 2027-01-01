package eino

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/modelstreamtest"
)

func TestSkillBehaviorToolBatchBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, code    string
		models, tools int64
	}{
		{"ordered", "", 2, 2},
		{"bad-second-schema", "invalid_tool_arguments", 1, 0},
		{"bad-second-wire", "invalid_tool_arguments", 1, 0},
		{"batch-limit", "tool_limit", 1, 0},
		{"reused-call-id", "duplicate_tool_call", 2, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, _, claim, ctx := maintenanceReviewFixture(t, 10)
			var calls atomic.Int64
			srv := httptest.NewServer(modelstreamtest.RequireStreaming(t, func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					second := `{"path":"result.txt"}`
					switch tc.name {
					case "bad-second-schema":
						second = `{"path":42}`
					case "bad-second-wire":
						second = `{"path":"result.txt","p\u0061th":"other.txt"}`
					}
					writeBehaviorAnswer(w, "", behaviorCall("first", "write_file", `{"path":"result.txt","content":"written"}`),
						behaviorCall("second", "read_file", second))
					return
				}
				var request struct {
					Messages []struct {
						Role, Content string
						ID            string `json:"tool_call_id"`
					}
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
					return
				}
				ms := request.Messages
				n := len(ms)
				if n < 2 || ms[n-2].Role != "tool" || ms[n-2].ID != "first" || ms[n-1].Role != "tool" || ms[n-1].ID != "second" {
					t.Error("tool batch responses were reordered or lost")
					return
				}
				if tc.name == "reused-call-id" {
					writeBehaviorAnswer(w, "", behaviorCall("first", "list_files", `{}`))
					return
				}
				writeBehaviorAnswer(w, modelstreamtest.ToolText(t, ms[n-1].Content))
			}))
			defer srv.Close()
			cfg := harness.SkillBehaviorModelConfig{Route: harness.ModelRoute{Model: "fixture", BaseURL: srv.URL}}
			if tc.name == "batch-limit" {
				cfg.MaxToolCalls = 1
			}
			evaluator, err := NewSkillBehaviorEvaluator(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			input := behaviorInput()
			input.Case.Assertions = []harness.SkillBehaviorAssertion{{ID: "answer", Kind: "output_equals", Expected: "written"}}
			got, err := evaluator.Evaluate(ctx, input)
			if err != nil || got.ErrorCode != tc.code || got.Passed != (tc.code == "") || got.ToolCalls != tc.tools || got.ModelCalls != tc.models || calls.Load() != tc.models {
				t.Fatalf("batch result %+v network calls %d err %v", got, calls.Load(), err)
			}
			receipts, err := store.Receipts(ctx, claim.Job.ID, 0, 10)
			if err != nil || int64(len(receipts)) != tc.models {
				t.Fatalf("receipts %+v err %v", receipts, err)
			}
			for _, receipt := range receipts {
				if receipt.State != "settled" || receipt.Stage != "behavior" {
					t.Fatalf("unsettled: %+v", receipt)
				}
			}
		})
	}
}
