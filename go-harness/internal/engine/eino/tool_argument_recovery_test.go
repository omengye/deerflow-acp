package eino

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	einosession "github.com/cloudwego/eino/adk/session"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func workspaceCall(id, args string) schema.ToolCall {
	return schema.ToolCall{ID: id, Type: "function", Function: schema.FunctionCall{Name: "read_workspace", Arguments: args}}
}

func checkRecoveredToolHistory(t *testing.T, messages []*schema.Message) {
	t.Helper()
	// Include provider-specific message metadata as well as the normal ToolCalls.
	data, err := json.Marshal(messages)
	if err != nil {
		t.Errorf("marshal model input: %v", err)
		return
	}
	for _, marker := range []string{"private-invalid-argument", "private-sibling-argument"} {
		if strings.Contains(string(data), marker) {
			t.Errorf("rejected tool call appeared in model input: %s", marker)
		}
	}
}

func TestToolArgumentRecoveryRejectsWholeGroupBeforeDispatch(t *testing.T) {
	target := &recordingTool{}
	fake := &scriptedModel{stream: func(_ context.Context, call int, input []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
		switch call {
		case 0:
			return limitedOutput("", "tool_calls", workspaceCall("completed", `{"value":"completed"}`)), nil
		case 1:
			// Some providers finish a tool group without returning token usage.
			return schema.StreamReaderFromArray([]*schema.Message{{
				Role: schema.Assistant, ResponseMeta: &schema.ResponseMeta{FinishReason: "tool_calls"},
				ToolCalls: []schema.ToolCall{
					workspaceCall("discarded-sibling", `{"value":"private-sibling-argument"}`),
					workspaceCall("malformed", `{"value":"private-invalid-argument"`),
				},
			}}), nil
		default:
			checkRecoveredToolHistory(t, input)
			if call == 4 && !slices.ContainsFunc(input, func(msg *schema.Message) bool {
				return msg.Role == schema.Assistant && strings.Contains(msg.Content, "done")
			}) {
				t.Error("follow-up lost the previous turn's final answer")
			}
			if call <= 3 && !slices.ContainsFunc(input, func(msg *schema.Message) bool {
				return msg.Role == schema.Tool && msg.ToolCallID == "completed" && strings.Contains(msg.Content, "completed")
			}) {
				t.Error("completed tool result missing from model context")
			}
			if call == 2 {
				// The corrected call is valid only after the provider's deltas are joined.
				index := 0
				first := workspaceCall("corrected", `{"value":`)
				first.Index = &index
				last := schema.ToolCall{Index: &index, Function: schema.FunctionCall{Arguments: `"fixed"}`}}
				return schema.StreamReaderFromArray([]*schema.Message{
					{Role: schema.Assistant, ToolCalls: []schema.ToolCall{first}},
					{Role: schema.Assistant, ToolCalls: []schema.ToolCall{last}, ResponseMeta: &schema.ResponseMeta{FinishReason: "tool_calls"}},
				}), nil
			}
			return limitedOutput("done", "stop"), nil
		}
	}}
	service, session, _ := runtimeWithReceiptModel(t, target, fake)
	ctx := context.Background()
	var runID string
	result, err := service.Run(ctx, "owner", session.ID, []harness.Content{{Type: "text", Text: "repair"}}, func(_ context.Context, event harness.RunEvent) error {
		if event.ToolCallID == "discarded-sibling" || event.ToolCallID == "malformed" {
			t.Errorf("rejected group emitted %s for %s", event.Kind, event.ToolCallID)
		}
		if event.Kind == "tool_start" && event.ToolCallID == "completed" {
			runID = event.RunID
		}
		return nil
	}, approveReceiptTool)
	if err != nil || result.StopReason != "end_turn" || fake.calls != 4 || target.calls.Load() != 2 || runID == "" {
		t.Fatalf("result=%+v error=%v model calls=%d tool calls=%d run=%q", result, err, fake.calls, target.calls.Load(), runID)
	}
	receipts, err := service.ListToolReceipts(ctx, "owner", session.ID)
	if err != nil || len(receipts) != 2 {
		t.Fatalf("receipts=%+v error=%v", receipts, err)
	}
	for _, receipt := range receipts {
		if receipt.RunID != runID || receipt.State != harness.ReceiptCompleted {
			t.Fatalf("unexpected receipt %+v for run %s", receipt, runID)
		}
	}
	if receipts[0].ToolCallID != "completed" || receipts[1].ToolCallID != "corrected" {
		t.Fatalf("unexpected receipt IDs %q and %q", receipts[0].ToolCallID, receipts[1].ToolCallID)
	}
	if _, err := service.Run(ctx, "owner", session.ID, []harness.Content{{Type: "text", Text: "next turn"}}, nil, approveReceiptTool); err != nil || fake.calls != 5 {
		t.Fatalf("follow-up error=%v model calls=%d", err, fake.calls)
	}
}

func TestToolArgumentRecoveryStopsAfterInvalidReissues(t *testing.T) {
	store := einosession.NewInMemoryStore[*schema.Message](nil)
	target := &recordingTool{}
	followup := false
	fake := &scriptedModel{stream: func(_ context.Context, call int, input []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
		checkRecoveredToolHistory(t, input)
		if followup {
			return limitedOutput("fresh turn", "stop"), nil
		}
		if call >= 3 {
			return nil, errors.New("ran past the two tool argument retries")
		}
		return limitedOutput("", "tool_use",
			workspaceCall(fmt.Sprintf("invalid-%d", call), `{"value":"private-invalid-argument"`)), nil
	}}
	engine := newTestEngine(t, Config{ChatModel: fake, SessionStore: store, Tools: []tool.BaseTool{target}})
	result, err := engine.Run(context.Background(), request("invalid-reissues"), func(_ context.Context, event harness.RunEvent) error {
		if event.ToolCallID != "" || event.Kind == "output_limit" {
			t.Errorf("unexpected %s event for %q", event.Kind, event.ToolCallID)
		}
		return nil
	}, allowTool)
	if !errors.Is(err, harness.ErrModelResponseInvalid) || errors.Is(err, harness.ErrNotFound) ||
		fake.calls != 3 || target.calls.Load() != 0 {
		t.Fatalf("result=%+v error=%v model calls=%d tool calls=%d", result, err, fake.calls, target.calls.Load())
	}
	followup = true
	result, err = engine.Run(context.Background(), request("after-invalid"), nil, allowTool)
	if err != nil || result.StopReason != "end_turn" || fake.calls != 4 || target.calls.Load() != 0 {
		t.Fatalf("follow-up result=%+v error=%v model calls=%d tool calls=%d", result, err, fake.calls, target.calls.Load())
	}
}

func TestToolArgumentRecoveryLimitSurvivesOutputContinuation(t *testing.T) {
	target := &recordingTool{}
	fake := &scriptedModel{stream: func(_ context.Context, call int, _ []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
		switch call {
		case 0, 2, 3:
			return limitedOutput("", "tool_calls", workspaceCall(fmt.Sprintf("bad-%d", call), `{"value":`)), nil
		case 1:
			return limitedOutput("The first part is ready. ", "length"), nil
		default:
			return nil, errors.New("output continuation reset the tool argument retry count")
		}
	}}
	engine := newTestEngine(t, Config{ChatModel: fake, Tools: []tool.BaseTool{target}})
	result, err := engine.Run(context.Background(), request("interleaved-retries"), nil, allowTool)
	if !errors.Is(err, harness.ErrModelResponseInvalid) || fake.calls != 4 || target.calls.Load() != 0 {
		t.Fatalf("result=%+v error=%v model calls=%d tool calls=%d", result, err, fake.calls, target.calls.Load())
	}
}
