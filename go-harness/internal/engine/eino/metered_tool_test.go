package eino

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	durablebudget "github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/hosttool"
)

type meteredToolProbe struct {
	tracked model.BaseChatModel
}

func (p *meteredToolProbe) Info(context.Context) (*hosttool.Spec, error) {
	type args struct {
		Value string `json:"value,omitempty"`
	}
	return hosttool.Describe[args]("read_workspace", "read a workspace value")
}
func (p *meteredToolProbe) Run(ctx context.Context, _ string) (string, error) {
	response, err := p.tracked.Generate(ctx, []*schema.Message{schema.UserMessage("isolated tool input")}, model.WithMaxTokens(32))
	if err != nil {
		return "", err
	}
	return response.Content, nil
}

func TestToolModelIsLazyAndChargesParentRun(t *testing.T) {
	for _, tc := range []struct {
		name  string
		limit int
		write bool
		stop  string
	}{
		{"ordinary_chat", 1, false, "end_turn"},
		{"tool_judgment", 3, true, "end_turn"},
		{"shared_limit", 1, true, "max_turn_requests"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limits := harness.BudgetLimits{MaxModelCalls: tc.limit, MaxTokens: 100000}
			_, ledger, req, scope := durableFixture(t, "tool-model-budget", limits)
			fake := &scriptedModel{stream: func(_ context.Context, call int, input []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
				if !tc.write || call == 2 {
					return textStream("done"), nil
				}
				if call == 0 {
					return streamedCall("memory-fixture", "read_workspace", "{}", 1), nil
				}
				if len(input) != 1 || input[0].Content != "isolated tool input" {
					t.Errorf("tool judge received unexpected history: %+v", input)
				}
				return textStream("decision"), nil
			}}
			probe := &meteredToolProbe{}
			engine := newTestEngine(t, Config{ChatModel: fake, Budget: limits, BudgetLedger: ledger,
				ExtensionFactory: func(context.Context, harness.RunRequest, json.RawMessage) (RunExtensions, error) {
					return RunExtensions{Tools: []hosttool.Tool{probe}, BindToolModel: func(m model.BaseChatModel) { probe.tracked = m }}, nil
				},
			})
			result, err := engine.Run(durablebudget.WithScope(t.Context(), scope), req, nil, allowTool)
			if err != nil || result.StopReason != tc.stop || fake.calls != tc.limit {
				t.Fatalf("stop=%s provider calls=%d err=%v", result.StopReason, fake.calls, err)
			}
			state, err := ledger.Snapshot(t.Context(), scope.RootBudgetID)
			if err != nil || state.ModelCalls != tc.limit || state.HeldTokens != 0 {
				t.Fatalf("durable budget=%+v err=%v", state, err)
			}
		})
	}
}
