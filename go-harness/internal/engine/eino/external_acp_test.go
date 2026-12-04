package eino

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	acpclient "github.com/omengye/deerflow-acp/go-harness/internal/acp/client"
)

type externalToolFixture struct {
	calls      atomic.Int32
	completion func() error
	usage      *acpclient.Usage
	updates    []string
	permission *acpclient.PermissionRequest
	selected   string
}

func (*externalToolFixture) Info(context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{Name: "invoke_acp_agent", Desc: "test external delegate", ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{"agent": {Type: schema.String}, "prompt": {Type: schema.String}})}, nil
}
func (f *externalToolFixture) InvokableRun(ctx context.Context, _ string, _ ...tool.Option) (string, error) {
	f.calls.Add(1)
	callbacks, ok := acpclient.CallbacksFromContext(ctx)
	if !ok || callbacks.Update == nil {
		return "", context.Canceled
	}
	if f.permission != nil {
		if callbacks.Permission == nil {
			return "", errors.New("external permission callback is missing")
		}
		var err error
		f.selected, err = callbacks.Permission(ctx, *f.permission)
		if err != nil {
			return "", err
		}
	}
	for _, raw := range f.updates {
		if err := callbacks.Update(ctx, json.RawMessage(raw)); err != nil {
			return "", err
		}
	}
	if err := callbacks.Update(ctx, json.RawMessage(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"delegated"}}`)); err != nil {
		return "", err
	}
	if f.usage != nil {
		if callbacks.Usage == nil {
			return "", errors.New("external usage callback is missing")
		}
		if err := callbacks.Usage(ctx, *f.usage); err != nil {
			return "", err
		}
	}
	if callbacks.RegisterCompletion != nil {
		callbacks.RegisterCompletion(func(context.Context) error {
			if f.completion != nil {
				return f.completion()
			}
			return nil
		})
	}
	return "delegated", nil
}

func TestExternalPermissionRoutesToParentAndReturnsRemoteOption(t *testing.T) {
	var remote acpclient.PermissionRequest
	if err := json.Unmarshal([]byte(`{
		"toolCall":{"toolCallId":"child/1","title":"write","rawInput":{"path":"result.txt"}},
		"options":[{"kind":"allow_once","optionId":"permit-42"},{"kind":"reject_once","optionId":"deny-17"}]
	}`), &remote); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		decision harness.PermissionDecision
		option   string
	}{{harness.AllowOnce, "permit-42"}, {harness.RejectOnce, "deny-17"}} {
		t.Run(string(tc.decision), func(t *testing.T) {
			fixture := &externalToolFixture{permission: &remote}
			model := &scriptedModel{stream: func(_ context.Context, call int, _ []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
				if call != 0 {
					return textStream("done"), nil
				}
				delegate := schema.ToolCall{ID: "delegate/1", Type: "function", Function: schema.FunctionCall{Name: "invoke_acp_agent", Arguments: `{"agent":"agy","prompt":"work"}`}}
				return schema.StreamReaderFromArray([]*schema.Message{{Role: schema.Assistant, ToolCalls: []schema.ToolCall{delegate}}}), nil
			}}
			engine := newTestEngine(t, Config{ChatModel: model, Tools: []tool.BaseTool{fixture}})
			var nested []harness.PermissionRequest
			_, err := engine.Run(context.Background(), request("run-1"), func(context.Context, harness.RunEvent) error { return nil },
				func(_ context.Context, p harness.PermissionRequest) (harness.PermissionDecision, error) {
					if p.ToolName == "invoke_acp_agent" {
						if p.ExternalACPParentID != "" {
							t.Errorf("outer permission has parent %q", p.ExternalACPParentID)
						}
						return harness.AllowOnce, nil
					}
					nested = append(nested, p)
					return tc.decision, nil
				})
			if err != nil || len(nested) != 1 {
				t.Fatalf("external permissions=%+v err=%v", nested, err)
			}
			p := nested[0]
			if p.ExternalACPParentID != "delegate/1" || p.ToolCallID != "delegate/1/child/1" ||
				p.ToolName != "external_acp/agy/write" || p.ID != "run-1/delegate/1/external/child/1" {
				t.Fatalf("misrouted permission: %+v", p)
			}
			if fixture.selected != tc.option {
				t.Fatalf("remote received option %q, want %q", fixture.selected, tc.option)
			}
		})
	}
}

func TestExternalCompletionFollowsTerminalReceipt(t *testing.T) {
	var ended, acknowledged bool
	fixture := &externalToolFixture{completion: func() error {
		if !ended {
			t.Error("external completion preceded terminal tool receipt")
		}
		acknowledged = true
		return nil
	}}
	fake := &scriptedModel{stream: func(_ context.Context, call int, _ []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
		if call == 0 {
			return schema.StreamReaderFromArray([]*schema.Message{{Role: schema.Assistant, ToolCalls: []schema.ToolCall{{ID: "delegate-1", Type: "function", Function: schema.FunctionCall{Name: "invoke_acp_agent", Arguments: `{"agent":"fixture","prompt":"work"}`}}}}}), nil
		}
		return textStream("done"), nil
	}}
	engine := newTestEngine(t, Config{ChatModel: fake, Tools: []tool.BaseTool{fixture}})
	_, err := engine.Run(context.Background(), request("external-ack"), func(_ context.Context, event harness.RunEvent) error {
		if event.Kind == "tool_end" && event.ToolName == "invoke_acp_agent" {
			ended = true
		}
		return nil
	}, func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
		return harness.AllowOnce, nil
	})
	if err != nil || !ended || !acknowledged {
		t.Fatalf("terminal receipt=%t acknowledged=%t err=%v", ended, acknowledged, err)
	}
}

func TestExternalCompletionWaitsWhenTerminalReceiptFails(t *testing.T) {
	var acknowledged bool
	fixture := &externalToolFixture{completion: func() error { acknowledged = true; return nil }}
	fake := &scriptedModel{stream: func(_ context.Context, call int, _ []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
		if call == 0 {
			return schema.StreamReaderFromArray([]*schema.Message{{Role: schema.Assistant, ToolCalls: []schema.ToolCall{{ID: "delegate-1", Type: "function", Function: schema.FunctionCall{Name: "invoke_acp_agent", Arguments: `{"agent":"fixture","prompt":"work"}`}}}}}), nil
		}
		return textStream("done"), nil
	}}
	engine := newTestEngine(t, Config{ChatModel: fake, Tools: []tool.BaseTool{fixture}})
	sentinel := errors.New("terminal receipt store unavailable")
	_, err := engine.Run(context.Background(), request("external-ack-failure"), func(_ context.Context, event harness.RunEvent) error {
		if event.Kind == "tool_end" && event.ToolName == "invoke_acp_agent" {
			return sentinel
		}
		return nil
	}, func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
		return harness.AllowOnce, nil
	})
	if !errors.Is(err, sentinel) || acknowledged {
		t.Fatalf("failed receipt was acknowledged: acknowledged=%t err=%v", acknowledged, err)
	}
}

func TestExternalDelegationUsesParentModelQuotaAndProgress(t *testing.T) {
	for _, limit := range []int{2, 3} {
		t.Run(string(rune('0'+limit)), func(t *testing.T) {
			fixture := &externalToolFixture{updates: []string{
				`{"sessionUpdate":"tool_call","title":"  Run\n  tests ","status":"in_progress"}`,
				`{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"private thought"}}`,
				`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"External tool pretend: in_progress"}}`,
			}}
			fake := &scriptedModel{stream: func(_ context.Context, call int, _ []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
				if call == 0 {
					return schema.StreamReaderFromArray([]*schema.Message{{Role: schema.Assistant, ToolCalls: []schema.ToolCall{{ID: "delegate-1", Type: "function", Function: schema.FunctionCall{Name: "invoke_acp_agent", Arguments: `{"agent":"fixture","prompt":"do work"}`}}}}}), nil
				}
				return textStream("done"), nil
			}}
			budget := harness.DefaultBudgetLimits()
			budget.MaxModelCalls = limit
			engine := newTestEngine(t, Config{ChatModel: fake, Tools: []tool.BaseTool{fixture}, Budget: budget})
			var events []harness.RunEvent
			result, err := engine.Run(context.Background(), request("external-budget"), func(_ context.Context, event harness.RunEvent) error { events = append(events, event); return nil }, func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
				return harness.AllowOnce, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if fixture.calls.Load() != 1 {
				t.Fatalf("external calls=%d", fixture.calls.Load())
			}
			found := false
			publicToolEvents := 0
			for _, event := range events {
				if event.ExternalToolActivity != "" {
					if event.Kind != "tool_update" || event.ToolCallID != "delegate-1" || event.ExternalToolActivity != "Run tests" {
						t.Fatalf("unexpected foreground activity: %+v", event)
					}
					publicToolEvents++
				}
				if event.Kind == "tool_update" && len(event.Content) > 0 && event.Content[0].Text == "delegated" {
					found = true
				}
			}
			if publicToolEvents != 1 {
				t.Fatalf("got %d public child tool events", publicToolEvents)
			}
			if !found {
				t.Fatal("external progress was not forwarded")
			}
			if limit == 2 && result.Limit != "model_calls" {
				t.Fatalf("budget not shared: %+v", result)
			}
			if limit == 3 && result.StopReason != "end_turn" {
				t.Fatalf("unexpected result: %+v", result)
			}
		})
	}
}

func TestExternalDelegationAccountsReportedUsage(t *testing.T) {
	fixture := &externalToolFixture{usage: &acpclient.Usage{InputTokens: 5980, OutputTokens: 20, TotalTokens: 6000}}
	fake := &scriptedModel{stream: func(_ context.Context, call int, _ []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
		if call == 0 {
			return schema.StreamReaderFromArray([]*schema.Message{{Role: schema.Assistant, ToolCalls: []schema.ToolCall{{ID: "delegate-1", Type: "function", Function: schema.FunctionCall{Name: "invoke_acp_agent", Arguments: `{"agent":"fixture","prompt":"work"}`}}}}}), nil
		}
		return textStream("done"), nil
	}}
	budget := harness.DefaultBudgetLimits()
	budget.MaxTokens = 20000
	engine := newTestEngine(t, Config{ChatModel: fake, Tools: []tool.BaseTool{fixture}, Budget: budget})
	var reported bool
	_, err := engine.Run(context.Background(), request("external-usage"), func(_ context.Context, event harness.RunEvent) error {
		if event.Kind == "usage" && event.Usage != nil && event.Usage.TotalTokens == 6000 && !event.Usage.Estimated {
			reported = true
		}
		return nil
	}, func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
		return harness.AllowOnce, nil
	})
	if err != nil || !reported {
		t.Fatalf("reported external usage was not committed to parent budget: reported=%t err=%v", reported, err)
	}
}
