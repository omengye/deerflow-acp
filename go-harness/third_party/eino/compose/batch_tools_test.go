package compose

import (
	"context"
	"fmt"
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/internal/core"
	"github.com/cloudwego/eino/schema"
)

// Exercise the actual node entry points with a restored, mixed-result batch.
// The finished tools are deliberately unavailable on the resuming worker.
func TestBatchToolsResumePendingOnly(t *testing.T) {
	for _, mode := range []string{"invoke", "stream"} {
		t.Run(mode, func(t *testing.T) {
			call := func(id string) schema.ToolCall {
				return schema.ToolCall{ID: id, Type: "function", Function: schema.FunctionCall{Name: "tool_" + id, Arguments: "{}"}}
			}
			saved := schema.AssistantMessage("", []schema.ToolCall{call("a"), call("b"), call("c")})
			state := &toolsInterruptAndRerunState{
				Input: saved, ExecutedTools: map[string]string{"a": "first"},
				ExecutedEnhancedTools: map[string]*schema.ToolResult{"c": {Parts: []schema.ToolOutputPart{{Type: schema.ToolPartTypeText, Text: "third"}}}},
			}
			ctx := core.AppendAddressSegment(context.Background(), "node", "tools", "")
			ctx = core.PopulateInterruptState(ctx, map[string]core.Address{"resume": core.GetCurrentAddress(ctx)}, map[string]core.InterruptState{"resume": {State: state}})
			type sourceKey struct{}
			var called, checked int
			adapter := &addressStateTool{name: "tool_b", run: func(ctx context.Context, _ string) (string, error) {
				called++
				return "second", nil
			}}
			node, err := NewToolNode(ctx, &ToolsNodeConfig{
				BatchTools: func(ctx context.Context, m *schema.Message, pending []schema.ToolCall) (context.Context, []tool.BaseTool, error) {
					if m != saved || len(pending) != 1 || pending[0].ID != "b" {
						return ctx, nil, fmt.Errorf("unexpected pending batch: %v", pending)
					}
					return context.WithValue(ctx, sourceKey{}, "original"), []tool.BaseTool{adapter}, nil
				},
				ToolCallMiddlewares: []ToolMiddleware{{Name: "permission", Invokable: func(next InvokableToolEndpoint) InvokableToolEndpoint {
					return func(ctx context.Context, in *ToolInput) (*ToolOutput, error) {
						if ctx.Value(sourceKey{}) != "original" || in.Name != "tool_b" || in.CallID != "b" {
							return nil, fmt.Errorf("wrong permission context for %q", in.CallID)
						}
						checked++
						return next(ctx, in)
					}
				}}},
			})
			require.NoError(t, err)
			var out []*schema.Message
			if mode == "invoke" {
				out, err = node.Invoke(ctx, nil)
			} else {
				stream, streamErr := node.Stream(ctx, nil)
				require.NoError(t, streamErr)
				defer stream.Close()
				var chunks [][]*schema.Message
				for {
					chunk, readErr := stream.Recv()
					if readErr == io.EOF {
						break
					}
					require.NoError(t, readErr)
					chunks = append(chunks, chunk)
				}
				out, err = schema.ConcatMessageArray(chunks)
			}
			require.NoError(t, err)
			require.Equal(t, 1, checked)
			require.Equal(t, 1, called)
			require.Len(t, out, 3)
			require.Equal(t, "first", out[0].Content)
			require.Equal(t, "second", out[1].Content)
			require.Len(t, out[2].UserInputMultiContent, 1)
			require.Equal(t, "third", out[2].UserInputMultiContent[0].Text)
			for i, id := range []string{"a", "b", "c"} {
				require.Equal(t, id, out[i].ToolCallID)
			}
		})
	}
}
