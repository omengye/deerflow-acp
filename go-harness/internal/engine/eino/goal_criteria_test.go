package eino

import (
	"context"
	"strings"
	"testing"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
)

type checkedGoalStore struct{ *testGoalStore }

func (s checkedGoalStore) GoalReceipts(context.Context, harness.RunRequest) (map[string]harness.ToolReceipt, error) {
	return map[string]harness.ToolReceipt{
		"read-1": {ToolName: "read_workspace", State: harness.ReceiptCompleted},
		"read-2": {ToolName: "read_workspace", State: harness.ReceiptCompleted},
	}, nil
}
func TestGoalCheckContinuationsAndForgedEvidence(t *testing.T) {
	for _, bad := range []bool{false, true} {
		store := checkedGoalStore{goalStore()}
		store.attempt.Goal.Objective = "Review\n- check source\n- check tests"
		fake := &scriptedModel{stream: func(_ context.Context, call int, input []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
			switch call {
			case 0, 3:
				id := "read-1"
				if call == 3 {
					id = "read-2"
					last := input[len(input)-1].Content
					if !strings.Contains(last, "check tests") || strings.Contains(last, "check source") {
						t.Errorf("continuation %s", last)
					}
				}
				return limitedOutput("", "tool_calls", schema.ToolCall{ID: id, Type: "function", Function: schema.FunctionCall{Name: "read_workspace", Arguments: "{}"}}), nil
			case 1, 4:
				return textStream("Reviewed."), nil
			case 2:
				if !strings.Contains(input[1].Content, `"id":"c2"`) || !strings.Contains(input[1].Content, "tool:read-1") {
					t.Error("missing check or evidence")
				}
				if bad {
					return textStream(`{"status":"achieved","reason":"yes","evidence":["tool:read-1"],"checks":[{"id":"c1","passed":true,"evidence":["tool:read-1"]},{"id":"c2","passed":true,"evidence":["tool:read-2"]}]}`), nil
				}
				return textStream(`{"status":"goal_not_met_yet","reason":"tests pending","next":"inspect tests","evidence":["tool:read-1"],"checks":[{"id":"c1","passed":true,"evidence":["tool:read-1"]},{"id":"c2","passed":false,"evidence":[]}]}`), nil
			case 5:
				return textStream(`{"status":"achieved","reason":"checked all","evidence":["tool:read-2"],"checks":[{"id":"c1","passed":true,"evidence":["tool:read-1"]},{"id":"c2","passed":true,"evidence":["tool:read-2"]}]}`), nil
			}
			t.Errorf("extra request %d", call)
			return textStream("unexpected"), nil
		}}
		engine := newTestEngine(t, Config{ChatModel: fake, GoalStore: store, GoalAutoContinue: true, Tools: []tool.BaseTool{&recordingTool{}}, Budget: harness.BudgetLimits{MaxModelCalls: 6}})
		res, err := engine.Run(context.Background(), request("check-goal"), nil, allowTool)
		want, n := "achieved", 2
		if bad {
			want, n = "missing_evidence", 1
		}
		if err != nil || res.StopReason != "end_turn" || len(store.evaluations) != n || store.evaluations[n-1].Status != want || fake.calls != n*3 || store.attempt.Continuations != n-1 {
			t.Fatalf("result=%v err=%v evaluations=%+v calls=%d", res, err, store.evaluations, fake.calls)
		}
	}
}
