package agent_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

// Clients recognize MCP tools by origin instead of the exposed tool name.
func TestPermissionRequestCarriesTheMCPOrigin(t *testing.T) {
	f := newFixture(t, engineFunc(func(ctx context.Context, req harness.RunRequest, emit harness.EventHandler, permission harness.PermissionHandler) (harness.RunResult, error) {
		call := harness.RunEvent{Kind: "tool_start", ToolCallID: "call-1", ToolName: "mcp_agent_team_send_member_c93df681f8d8fd89", Status: "pending", Arguments: json.RawMessage(`{}`)}
		if err := emit(ctx, call); err != nil {
			return harness.RunResult{}, err
		}
		if _, err := permission(ctx, harness.PermissionRequest{
			ID: "approval-1", ToolCallID: "call-1", SessionID: req.Session.ID, RunID: req.RunID, ConfigVersion: req.Session.ConfigVersion,
			ToolName: call.ToolName, Arguments: json.RawMessage(`{}`), MCPServer: "agent-team", MCPTool: "send_member",
		}); err != nil {
			return harness.RunResult{}, err
		}
		return harness.RunResult{StopReason: "end_turn"}, nil
	}))
	c := connect(t, f.service)
	c.initialize(t)
	sessionID := c.newSession(t, f.cwd)
	id := c.request(t, "session/prompt", promptParams(sessionID, "delegate"))
	update(t, c.read(t), sessionID, "tool_call")
	permission := c.read(t)
	if permission.Method != "session/request_permission" || permission.ID == nil {
		t.Fatalf("reverse request=%+v", permission)
	}
	var params struct {
		Meta struct {
			DeerFlow struct {
				Server string `json:"mcpServer"`
				Tool   string `json:"mcpTool"`
			} `json:"deerflow"`
		} `json:"_meta"`
	}
	if err := json.Unmarshal(permission.Params, &params); err != nil {
		t.Fatal(err)
	}
	if params.Meta.DeerFlow.Server != "agent-team" || params.Meta.DeerFlow.Tool != "send_member" {
		t.Fatalf("permission has no MCP origin: %s", permission.Params)
	}
	c.send(t, map[string]any{"jsonrpc": "2.0", "id": permission.ID, "result": map[string]any{"outcome": map[string]string{"outcome": "selected", "optionId": "allow_once"}}})
	stopReason(t, c.success(t, id), "end_turn")
}
