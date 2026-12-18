package eino

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/toolidentity"
)

type namedBuiltinTool struct {
	toolidentity.Native
	name  string
	calls *atomic.Int32
}

func (n *namedBuiltinTool) Info(context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{Name: n.name, Desc: "test tool"}, nil
}

func (n *namedBuiltinTool) InvokableRun(_ context.Context, _ string, _ ...tool.Option) (string, error) {
	n.calls.Add(1)
	return "ok", nil
}

func TestPermissionRulesEnforcedInToolMiddleware(t *testing.T) {
	var readCalls, bashCalls, askCalls atomic.Int32
	readTool := &namedBuiltinTool{Native: toolidentity.Builtin("read_file"), name: "read_file", calls: &readCalls}
	bashTool := &namedBuiltinTool{Native: toolidentity.Builtin("bash"), name: "bash", calls: &bashCalls}

	envArgs, _ := json.Marshal(map[string]string{"path": ".env"})
	gitArgs, _ := json.Marshal(map[string]string{"command": "git status"})
	compoundArgs, _ := json.Marshal(map[string]string{"command": "git status && whoami"})

	fake := &scriptedModel{stream: func(_ context.Context, call int, _ []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
		switch call {
		case 0:
			return schema.StreamReaderFromArray([]*schema.Message{{
				Role: schema.Assistant,
				ToolCalls: []schema.ToolCall{
					{ID: "c1", Type: "function", Function: schema.FunctionCall{Name: "read_file", Arguments: string(envArgs)}},
					{ID: "c2", Type: "function", Function: schema.FunctionCall{Name: "bash", Arguments: string(gitArgs)}},
					{ID: "c3", Type: "function", Function: schema.FunctionCall{Name: "bash", Arguments: string(compoundArgs)}},
				},
			}}), nil
		default:
			return textStream("done"), nil
		}
	}}

	e := newTestEngine(t, Config{
		ChatModel:      fake,
		Model:          "fixture",
		Tools:          []tool.BaseTool{readTool, bashTool},
		PermissionMode: harness.PermissionModeDangerous,
		PermissionRules: harness.PermissionRuleSet{
			{Action: harness.PermissionActionDeny, Tool: "read_file", PathPattern: "**/.env", Note: "block env files"},
			{Action: harness.PermissionActionAllow, Tool: "bash", CommandPrefix: "git status"},
		},
	})

	req := request("perm-rules")
	req.Session.CWD = t.TempDir()
	res, err := e.Run(context.Background(), req, nil, func(_ context.Context, p harness.PermissionRequest) (harness.PermissionDecision, error) {
		askCalls.Add(1)
		if p.ToolName == "read_file" {
			t.Errorf("denied read_file should not prompt user")
		}
		return harness.AllowOnce, nil
	})
	if err != nil || res.StopReason != "end_turn" {
		t.Fatalf("result=%+v err=%v", res, err)
	}
	if readCalls.Load() != 0 {
		t.Fatalf("denied read_file on .env must not execute; calls=%d", readCalls.Load())
	}
	if bashCalls.Load() != 2 {
		t.Fatalf("expected both git status (auto-allowed) and compound bash (user-approved) to run; calls=%d", bashCalls.Load())
	}
	if askCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 permission prompt (only for compound command); askCalls=%d", askCalls.Load())
	}
}
