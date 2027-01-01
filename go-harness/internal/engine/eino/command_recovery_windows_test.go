package eino

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/sandbox"
	nativetools "github.com/omengye/deerflow-acp/go-harness/internal/tools"
)

func TestModelCommandDescriptionsUseToolContract(t *testing.T) {
	ctx := t.Context()
	backend, err := sandbox.New(ctx, harness.SandboxConfig{Enabled: true, Provider: harness.SandboxPowerShell, AllowShell: true}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	execute, err := nativetools.CommandTool(backend, harness.SandboxPowerShell)
	if err != nil {
		t.Fatal(err)
	}
	bash, err := nativetools.BashTool(backend, harness.SandboxPowerShell)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		command  tool.BaseTool
		args     string
		wantArgs map[string]string
		state    harness.ReceiptState
	}{
		{"execute", HostTool(execute), `{"description":"explain","script":"Get-Location"}`, map[string]string{"script": "Get-Location"}, harness.ReceiptCompleted},
		{"bash with description", HostTool(bash), `{"command":"Get-Location","description":"explain"}`, map[string]string{"command": "Get-Location", "description": "explain"}, harness.ReceiptCompleted},
		{"bash without description", HostTool(bash), `{"command":"Get-Location"}`, map[string]string{"command": "Get-Location"}, harness.ReceiptCompleted},
		{"extra field", HostTool(execute), `{"script":"Get-Location","description":"explain","other":true}`, nil, harness.ReceiptNotExecuted},
		{"invalid description type", HostTool(execute), `{"script":"Get-Location","description":42}`, nil, harness.ReceiptNotExecuted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service, session, _ := runtimeWithReceiptInvocation(t, tc.command, tc.args)
			var args map[string]string
			dispatches := 0
			observe := func(_ context.Context, event harness.RunEvent) error {
				switch event.Kind {
				case "tool_start":
					return json.Unmarshal(event.Arguments, &args)
				case "tool_execute":
					dispatches++
				}
				return nil
			}
			_, err := service.Run(ctx, "owner", session.ID, []harness.Content{{Type: "text", Text: "run"}}, observe, approveReceiptTool)
			if err != nil {
				t.Fatal(err)
			}
			receipts, err := service.ListToolReceipts(ctx, "owner", session.ID)
			if err != nil || len(receipts) != 1 || receipts[0].State != tc.state {
				t.Fatalf("receipts = %+v, err = %v", receipts, err)
			}
			wantDispatches := 0
			if tc.state == harness.ReceiptCompleted {
				wantDispatches = 1
			}
			if !maps.Equal(args, tc.wantArgs) || dispatches != wantDispatches {
				t.Fatalf("arguments = %v, dispatches = %d", args, dispatches)
			}
		})
	}
}

// Exercise the real PowerShell process, Eino adapter, durable receipt, model
// correction, and subsequent prompt. No user paths or external services run.
func TestPowerShellFailureContinuesConversation(t *testing.T) {
	for _, partial := range []bool{false, true} {
		name := "parser_error"
		if partial {
			name = "failed_after_partial_effect"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			workspace := t.TempDir()
			backend, err := sandbox.New(ctx, harness.SandboxConfig{Enabled: true, Provider: harness.SandboxPowerShell, AllowShell: true}, workspace)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = backend.Close() })
			command, err := nativetools.CommandTool(backend, harness.SandboxPowerShell)
			if err != nil {
				t.Fatal(err)
			}
			bad := "foreach ($p in @('fixture')) { $p } | Sort-Object"
			good := "[Console]::Write('corrected')"
			if partial {
				bad = "[IO.File]::AppendAllText('effect.txt', 'once'); exit 7"
				good = "[Console]::Write([IO.File]::ReadAllText('effect.txt'))"
			}
			model := &scriptedModel{stream: func(_ context.Context, call int, input []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
				if call > 1 {
					return textStream("conversation continued"), nil
				}
				script, id := bad, "bad-command"
				if call == 1 {
					seen := false
					for _, message := range input {
						if message.Role == schema.Tool && message.ToolCallID == id && strings.Contains(message.Content, "Tool failed") && strings.Contains(message.Content, `"terminationConfirmed":true`) && strings.Contains(message.Content, "Partial effects") {
							seen = true
						}
					}
					if !seen {
						t.Error("model lost the failed command's diagnostic evidence")
					}
					script, id = good, "corrected-command"
				}
				args, _ := json.Marshal(map[string]any{"script": script})
				return schema.StreamReaderFromArray([]*schema.Message{{Role: schema.Assistant, ToolCalls: []schema.ToolCall{{ID: id, Type: "function", Function: schema.FunctionCall{Name: "execute", Arguments: string(args)}}}}}), nil
			}}
			service, session, _ := runtimeWithReceiptModel(t, HostTool(command), model)
			result, err := service.Run(ctx, "owner", session.ID, []harness.Content{{Type: "text", Text: "run"}}, nil, approveReceiptTool)
			if err != nil || result.StopReason != "end_turn" || model.calls != 3 {
				t.Fatalf("result=%+v err=%v model calls=%d", result, err, model.calls)
			}
			receipts, err := service.ListToolReceipts(ctx, "owner", session.ID)
			if err != nil || len(receipts) != 2 {
				t.Fatalf("receipts=%+v err=%v", receipts, err)
			}
			for _, receipt := range receipts {
				want := harness.ReceiptCompleted
				if receipt.ToolCallID == "bad-command" {
					want = harness.ReceiptFailed
					if receipt.Error == "" {
						t.Error("failure receipt lost its error")
					}
				}
				if receipt.State != want {
					t.Fatalf("receipt=%+v want=%s", receipt, want)
				}
			}
			if _, err = service.Run(ctx, "owner", session.ID, []harness.Content{{Type: "text", Text: "next prompt"}}, nil, approveReceiptTool); err != nil {
				t.Fatalf("next prompt blocked: %v", err)
			}
			if partial {
				body, err := os.ReadFile(filepath.Join(workspace, "effect.txt"))
				if err != nil || string(body) != "once" {
					t.Fatalf("failed write was replayed or rolled back: %q %v", body, err)
				}
			}
		})
	}
}
