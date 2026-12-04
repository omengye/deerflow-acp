package eino

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestPreflightRejectsMalformedArgumentsWithoutOrphanReceipt(t *testing.T) {
	for _, adapter := range []string{"invoke", "stream", "enhanced invoke", "enhanced stream"} {
		t.Run(adapter, func(t *testing.T) {
			ctx := t.Context()
			m := &toolMiddleware{io: newRunIO(ctx), sink: &eventSink{callback: func(_ context.Context, e harness.RunEvent) error {
				t.Errorf("unexpected event before argument validation: %s", e.Kind)
				return harness.ErrNotFound
			}, active: map[string]string{}, finished: map[string]bool{}}}
			defer m.io.closeAndWait()
			tc := &adk.ToolContext{Name: "read_workspace", CallID: "bad-call"}
			const args = `{"value":`
			var err error
			switch adapter {
			case "invoke":
				call, _ := m.WrapInvokableToolCall(ctx, nil, tc)
				_, err = call(ctx, args)
			case "stream":
				call, _ := m.WrapStreamableToolCall(ctx, nil, tc)
				_, err = call(ctx, args)
			case "enhanced invoke":
				call, _ := m.WrapEnhancedInvokableToolCall(ctx, nil, tc)
				_, err = call(ctx, &schema.ToolArgument{Text: args})
			case "enhanced stream":
				call, _ := m.WrapEnhancedStreamableToolCall(ctx, nil, tc)
				_, err = call(ctx, &schema.ToolArgument{Text: args})
			}
			if err == nil || err.Error() != "tool arguments are not valid JSON" {
				t.Fatalf("startup error = %v", err)
			}
		})
	}
}

func TestStartupPermissionDenialRequiresDurableTerminalReceipt(t *testing.T) {
	// A persistence callback can itself reject an event. Even with the same
	// cause as the tool denial, its failure must reach the run.
	writeErr := harness.ErrPermissionDenied
	for _, failAt := range []string{"", "tool_start", "tool_end"} {
		t.Run("fail_at_"+failAt, func(t *testing.T) {
			ctx := t.Context()
			var events []string
			m := &toolMiddleware{
				io: newRunIO(ctx), budget: &runBudget{}, protected: map[string]bool{"read_workspace": true},
				sink: &eventSink{active: map[string]string{}, finished: map[string]bool{}, callback: func(_ context.Context, e harness.RunEvent) error {
					events = append(events, e.Kind)
					if e.Kind == failAt {
						return writeErr
					}
					return nil
				}},
			}
			defer m.io.closeAndWait()
			call, _ := m.WrapInvokableToolCall(ctx, nil, &adk.ToolContext{Name: "read_workspace", CallID: "denied"})
			output, err := call(ctx, "{}")
			want := []string{"tool_start", "tool_end"}
			if failAt == "tool_start" {
				want = want[:1]
			}
			if !slices.Equal(events, want) {
				t.Fatalf("events = %v, want %v", events, want)
			}
			if failAt == "" {
				if err != nil || output != "Tool permission denied; no operation was performed." {
					t.Fatalf("permission denial = %q, %v", output, err)
				}
			} else if !errors.Is(err, writeErr) || output != "" {
				t.Fatalf("receipt failure = %q, %v", output, err)
			}
		})
	}
}
