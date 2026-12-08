package eino

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/agents"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
)

func delegateReaderMessage() *schema.StreamReader[*schema.Message] {
	return schema.StreamReaderFromArray([]*schema.Message{{Role: schema.Assistant, ToolCalls: []schema.ToolCall{{ID: "delegate", Type: "function", Function: schema.FunctionCall{Name: "task", Arguments: `{"subagent_type":"reader","prompt":"inspect","description":"inspect"}`}}}}})
}

func TestExpiredChildLeaseReturnsJoinedFailureToHealthyParent(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "roles.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	controller, err := agents.NewController(store.DB())
	if err != nil {
		t.Fatal(err)
	}
	underlying := &recordingTool{}
	fake := &scriptedModel{stream: func(ctx context.Context, call int, input []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
		switch call {
		case 0:
			return delegateReaderMessage(), nil
		case 1:
			work := ctx.Value(roleWorkKey{}).(roleWork)
			// Expire this attempt before dispatch, without a wall-clock sleep.
			if _, err := store.DB().ExecContext(ctx, "UPDATE harness_agent_attempts SET reserved_ns=0 WHERE id=?", work.attempt.ID()); err != nil {
				return nil, err
			}
			return schema.StreamReaderFromArray([]*schema.Message{{Role: schema.Assistant, ToolCalls: []schema.ToolCall{{ID: "fenced-read", Type: "function", Function: schema.FunctionCall{Name: "read_workspace", Arguments: "{}"}}}}}), nil
		default:
			for _, message := range input {
				if message.Role == schema.Tool && strings.Contains(message.Content, "lost its execution lease") && !strings.Contains(message.Content, "outcome and effects are unconfirmed") {
					return textStream("parent kept other results"), nil
				}
			}
			return nil, errors.New("parent did not receive the lease failure")
		}
	}}
	e, err := New(context.Background(), Config{ChatModel: fake, Delegations: controller, Tools: []tool.BaseTool{underlying}, Subagents: &harness.SubagentsConfig{CustomAgents: map[string]harness.AgentConfig{"reader": {Description: "reader", SystemPrompt: "read"}}}})
	if err != nil {
		t.Fatal(err)
	}
	result, err := e.Run(context.Background(), request("lost-child-lease"), nil, allowTool)
	if err != nil || result.StopReason != "end_turn" || fake.calls != 3 || underlying.calls.Load() != 0 {
		t.Fatalf("result=%+v err=%v model calls=%d tool calls=%d", result, err, fake.calls, underlying.calls.Load())
	}
}

func TestLostLeaseCannotMaskUncertainChildEffects(t *testing.T) {
	lost := harness.ErrSubagentLeaseLost
	if !recoverableRoleLeaseLoss(errors.Join(lost, context.Canceled)) {
		t.Fatal("a fenced attempt and its local cancellation should reach the parent")
	}
	for _, err := range []error{
		&roleEffectFailure{cause: lost},
		errors.Join(lost, harness.ErrCommandUncertain),
		errors.Join(lost, &budget.PersistenceError{Operation: "settle", Err: context.DeadlineExceeded}),
		errors.Join(lost, errors.New("unfinished approval")),
	} {
		if recoverableRoleLeaseLoss(err) {
			t.Fatalf("unexpected recoverable child failure: %v", err)
		}
	}
}

func TestConfiguredRoleFailureReturnsToParentAfterJoining(t *testing.T) {
	for _, tc := range []string{"provider-start", "provider-stream", "provider-after-tool", "role-turn-limit"} {
		t.Run(tc, func(t *testing.T) {
			var stopped atomic.Bool
			failure := errors.New("fixture upstream unavailable")
			underlying := &recordingTool{}
			fake := &scriptedModel{stream: func(ctx context.Context, call int, input []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
				if call == 0 {
					return delegateReaderMessage(), nil
				}
				if call == 1 && (tc == "provider-after-tool" || tc == "role-turn-limit") {
					return schema.StreamReaderFromArray([]*schema.Message{{Role: schema.Assistant, ToolCalls: []schema.ToolCall{{ID: "known-effect", Type: "function", Function: schema.FunctionCall{Name: "read_workspace", Arguments: `{}`}}}}}), nil
				}
				if call == 2 && tc == "role-turn-limit" {
					return limitedOutput("", "tool_calls", workspaceCall("known-effect-2", `{"value":"second"}`)), nil
				}
				if call == 1 || call == 2 && tc == "provider-after-tool" {
					if tc != "provider-stream" {
						stopped.Store(true)
						return nil, failure
					}
					r, w := schema.Pipe[*schema.Message](1)
					go func() {
						defer w.Close()
						w.Send(&schema.Message{Role: schema.Assistant, Content: "partial"}, nil)
						w.Send(nil, failure)
						// The native graph can terminate after the first error. The
						// parent must still wait for cooperative provider teardown.
						time.Sleep(25 * time.Millisecond)
						w.Send(nil, errors.New("late provider read error"))
						stopped.Store(true)
					}()
					return r, nil
				}
				if tc != "role-turn-limit" && !stopped.Load() {
					t.Error("parent continued before child provider joined")
				}
				found := false
				for _, m := range input {
					if m.Role == schema.Tool && strings.Contains(m.Content, "completed tool receipts remain authoritative") {
						found = true
						if tc == "role-turn-limit" && !strings.Contains(m.Content, "iteration limit") {
							t.Errorf("parent lost the iteration limit reason: %s", m.Content)
						}
					}
				}
				if !found {
					t.Error("parent did not receive child failure result")
				}
				return textStream("parent handled child failure"), nil
			}}
			role := harness.AgentConfig{Description: "reader", SystemPrompt: "read", Tools: []string{"read_workspace"}}
			cfg := Config{ChatModel: fake, Tools: []tool.BaseTool{underlying}, Subagents: &harness.SubagentsConfig{CustomAgents: map[string]harness.AgentConfig{"reader": role}}}
			if tc == "role-turn-limit" {
				cfg.MaxIterations = 2
			}
			e, err := New(context.Background(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			var mu sync.Mutex
			var events []harness.RunEvent
			result, err := e.Run(context.Background(), request(tc), func(_ context.Context, event harness.RunEvent) error {
				mu.Lock()
				defer mu.Unlock()
				events = append(events, event)
				return nil
			}, allowTool)
			if err != nil || result.StopReason != "end_turn" {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			wantEffects := int32(0)
			if tc == "provider-after-tool" {
				wantEffects = 1
			} else if tc == "role-turn-limit" {
				wantEffects = 2
			}
			if underlying.calls.Load() != wantEffects {
				t.Fatalf("tool calls=%d want=%d", underlying.calls.Load(), wantEffects)
			}
			var failed, known int
			for _, event := range events {
				if event.Kind == "subagent_end" && event.Status == "failed" {
					failed++
				}
				if event.Kind == "tool_end" && strings.HasPrefix(event.ToolCallID, "known-effect") && event.Status == "completed" {
					known++
				}
			}
			if failed != 1 || known != int(wantEffects) {
				t.Fatalf("failed delegation=%d completed receipts=%d", failed, known)
			}
		})
	}
}

func TestFreshRolePassesThirtyTurnsAndPinnedRoleKeepsItsPolicy(t *testing.T) {
	legacy := &harness.SubagentsConfig{MaxTurns: rolePointer(20), CustomAgents: map[string]harness.AgentConfig{
		"reader": {Description: "reader", SystemPrompt: "read", Tools: []string{"read_workspace"}, MaxTurns: rolePointer(30)},
	}}
	catalog, err := agents.Snapshot(legacy)
	if err != nil {
		t.Fatal(err)
	}
	reader := &recordingTool{}
	fake := &scriptedModel{stream: func(_ context.Context, call int, input []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
		if call == 0 {
			return delegateReaderMessage(), nil
		}
		for _, msg := range input {
			if msg.Role == schema.Tool && msg.ToolCallID == "delegate" {
				if !strings.Contains(msg.Content, "child report") {
					t.Errorf("child did not return its report: %s", msg.Content)
				}
				return textStream("parent complete"), nil
			}
		}
		if call <= 30 {
			return limitedOutput("", "tool_calls", workspaceCall(fmt.Sprintf("read-%d", call), fmt.Sprintf(`{"value":"line %d"}`, call))), nil
		}
		return textStream("child report"), nil
	}}
	e, err := New(context.Background(), Config{Model: "fixture", ChatModel: fake, Tools: []tool.BaseTool{reader}, Subagents: legacy})
	if err != nil {
		t.Fatal(err)
	}
	result, err := e.Run(context.Background(), request("legacy-role-cap"), nil, allowTool)
	if err != nil || result.StopReason != "end_turn" || reader.calls.Load() != 30 || fake.calls != 33 {
		t.Fatalf("result=%+v err=%v reads=%d model calls=%d", result, err, reader.calls.Load(), fake.calls)
	}
	restored, err := e.WithRoleCatalog(catalog)
	if err != nil {
		t.Fatal(err)
	}
	spec, err := restored.ResolveRole("reader", "fixture", nil)
	if err != nil || spec.MaxTurns != 30 {
		t.Fatalf("pinned role changed on restore: turns=%d err=%v", spec.MaxTurns, err)
	}
}

func TestConfiguredRoleUncertainToolReturnsToAgent(t *testing.T) {
	for _, effectErr := range []error{errors.New("effect was started but confirmation was lost"), harness.ErrCommandUncertain} {
		t.Run(fmt.Sprint(effectErr), func(t *testing.T) {
			fake := &scriptedModel{stream: func(_ context.Context, call int, input []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
				if call == 0 {
					return delegateReaderMessage(), nil
				}
				if call == 1 {
					return schema.StreamReaderFromArray([]*schema.Message{{Role: schema.Assistant, ToolCalls: []schema.ToolCall{{ID: "unknown-effect", Type: "function", Function: schema.FunctionCall{Name: "read_workspace", Arguments: `{}`}}}}}), nil
				}
				if call == 2 {
					seen := false
					for _, message := range input {
						seen = seen || message.Role == schema.Tool && strings.Contains(message.Content, effectErr.Error()) && strings.Contains(message.Content, "effects are unconfirmed")
					}
					if !seen {
						t.Error("child did not receive uncertain tool evidence")
					}
				}
				return textStream("Unable to verify the result; stopping this attempt."), nil
			}}
			underlying := &receiptEffectTool{run: func(context.Context) (string, error) { return "", effectErr }}
			e, err := New(context.Background(), Config{ChatModel: fake, Tools: []tool.BaseTool{underlying}, Subagents: &harness.SubagentsConfig{CustomAgents: map[string]harness.AgentConfig{"reader": {Description: "reader", SystemPrompt: "read"}}}})
			if err != nil {
				t.Fatal(err)
			}
			_, err = e.Run(context.Background(), request("unknown-child-effect"), nil, allowTool)
			if err != nil || fake.calls != 4 {
				t.Fatalf("agent could not handle uncertain effect: calls=%d err=%v", fake.calls, err)
			}
		})
	}
}

func TestConfiguredRoleUsagePersistenceErrorCannotBecomeFailureResult(t *testing.T) {
	failure := errors.New("usage persistence failed")
	fake := &scriptedModel{stream: func(_ context.Context, call int, _ []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
		if call == 0 {
			return delegateReaderMessage(), nil
		}
		if call == 1 {
			return nil, errors.New("upstream unavailable")
		}
		t.Error("parent continued after lost usage write")
		return textStream("unexpected"), nil
	}}
	e, err := New(context.Background(), Config{ChatModel: fake, Subagents: &harness.SubagentsConfig{CustomAgents: map[string]harness.AgentConfig{"reader": {Description: "reader", SystemPrompt: "read"}}}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.Run(context.Background(), request("usage-failure"), func(_ context.Context, event harness.RunEvent) error {
		if event.Kind == "usage" && fake.calls > 1 {
			return failure
		}
		return nil
	}, allowTool)
	if !errors.Is(err, failure) {
		t.Fatalf("storage failure lost: %v", err)
	}
}
