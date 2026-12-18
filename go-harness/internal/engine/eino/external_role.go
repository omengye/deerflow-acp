package eino

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/toolidentity"
)

// ExternalRole is constructed only from a persisted, authorized background
// recipe. Observers never choose arguments, commands or tool permissions.
type ExternalRole struct {
	Agent, Prompt  string
	WorkspaceReady func(context.Context, string) error
	Update         func(context.Context, json.RawMessage) error
	Finish         func(context.Context) error
	Permission     harness.PermissionHandler
}

type externalRoleKey struct{}

func WithExternalRole(ctx context.Context, job *ExternalRole) context.Context {
	return context.WithValue(ctx, externalRoleKey{}, job)
}

// The host fixes the single tool call. Using the native tool runner preserves
// its permission checkpoint, budget and terminal receipt without an extra
// provider request to translate or rewrite the approved instruction.
func (e *Engine) externalRoleAgent(ctx context.Context, name string, job *ExternalRole, resources *roleResources, lifecycle *runIO) (adk.ResumableAgent, error) {
	const toolName = "invoke_acp_agent"
	var delegate tool.BaseTool
	for _, item := range resources.tools {
		if toolidentity.IsBuiltin(item, toolName) {
			delegate = item
			break
		}
	}
	if delegate == nil {
		return nil, harness.ErrPermissionDenied
	}
	args, err := json.Marshal(map[string]string{"agent": job.Agent, "prompt": job.Prompt})
	if err != nil {
		return nil, err
	}
	turn := &externalDispatch{call: schema.ToolCall{ID: "acp-" + resources.request.RunID, Type: "function", Function: schema.FunctionCall{Name: toolName, Arguments: string(args)}}}
	policy := &harness.ToolPolicy{Allowlist: []string{toolName}}
	session := resources.request.Session
	middleware := &toolMiddleware{
		sink: resources.sink, io: lifecycle, budget: resources.budget, policy: policy, disallowSecrets: true,
		permissionMode: e.config.PermissionMode, trusted: map[string]bool{toolName: true}, protected: map[string]bool{toolName: e.config.PermissionMode.RequiresToolPermission(toolName, true)},
		permissionRules: e.config.PermissionRules, workspace: session.CWD,
		teamControlled: session.TeamControlled(), readOnly: session.Mode == "plan" || session.ApprovalMode == harness.ApprovalReadOnly,
		permissions: resources.permissions, externalRole: job,
	}
	return adk.NewChatModelAgent(ctx, &adk.ChatModelAgentConfig{
		Name: name, Description: "Delegate the approved instruction to the configured external ACP agent.",
		Model: turn, MaxIterations: 3, ToolsConfig: adk.ToolsConfig{ToolsNodeConfig: compose.ToolsNodeConfig{Tools: []tool.BaseTool{delegate}}},
		Handlers: []adk.ChatModelAgentMiddleware{&roleContextMiddleware{request: resources.request}, middleware},
	})
}

type externalDispatch struct{ call schema.ToolCall }

func (d *externalDispatch) Generate(ctx context.Context, input []*schema.Message, _ ...model.Option) (*schema.Message, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for i := len(input) - 1; i >= 0; i-- {
		m := input[i]
		if m == nil {
			continue
		}
		if m.Role == schema.Tool && m.ToolCallID == d.call.ID {
			return schema.AssistantMessage(m.Content, nil), nil
		}
		for _, c := range m.ToolCalls {
			if c.ID == d.call.ID {
				return nil, errors.New("external task has no committed tool response")
			}
		}
	}
	return schema.AssistantMessage("", []schema.ToolCall{d.call}), nil
}

func (d *externalDispatch) Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	message, err := d.Generate(ctx, input, opts...)
	if err != nil {
		return nil, err
	}
	return schema.StreamReaderFromArray([]*schema.Message{message}), nil
}
