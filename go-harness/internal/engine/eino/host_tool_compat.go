package eino

import (
	"context"
	"encoding/gob"
	"encoding/json"
	"errors"

	"github.com/cloudwego/eino/adk"
	einoskill "github.com/cloudwego/eino/adk/middlewares/skill"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
	legacyjson "github.com/eino-contrib/jsonschema"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/hosttool"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
	"github.com/omengye/deerflow-acp/go-harness/internal/skills"
	"github.com/omengye/deerflow-acp/go-harness/internal/toolidentity"
	"github.com/omengye/deerflow-acp/go-harness/internal/tools"
)

func init() {
	// Eino checkpoints tool annotations as interface values.
	gob.Register(map[string]any{})
	gob.Register([]any{})
	schema.Register[interaction.TaskWait]()
	schema.Register[*interaction.TaskWaitInterrupt]()
}

// The legacy runner and ADK read the same pinned, role-scoped catalog.
// Only the legacy runner needs middleware to expose its skill loader.
type legacySkills struct{ snapshot *skills.Snapshot }

func (s legacySkills) List(ctx context.Context) ([]einoskill.FrontMatter, error) {
	items, err := s.snapshot.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]einoskill.FrontMatter, 0, len(items))
	for _, item := range items {
		out = append(out, einoskill.FrontMatter{Name: item.Name, Description: item.Description})
	}
	return out, nil
}

func (s legacySkills) Get(ctx context.Context, name string) (einoskill.Skill, error) {
	doc, err := s.snapshot.Get(ctx, name)
	if err != nil {
		return einoskill.Skill{}, err
	}
	content, err := s.snapshot.BuildContent(ctx, doc)
	if err != nil {
		return einoskill.Skill{}, err
	}
	return einoskill.Skill{FrontMatter: einoskill.FrontMatter{Name: doc.Name, Description: doc.Description}, Content: content, BaseDirectory: doc.BaseDirectory}, nil
}

func legacySkillHandler(ctx context.Context, reader hosttool.Tool) (adk.ChatModelAgentMiddleware, error) {
	src, ok := reader.(interface{ SkillSnapshot() *skills.Snapshot })
	if !ok || !toolidentity.IsBuiltin(reader, "read_skill_file") || src.SkillSnapshot() == nil {
		return nil, harness.ErrPermissionDenied
	}
	return einoskill.NewMiddleware(ctx, &einoskill.Config{
		Backend: legacySkills{snapshot: src.SkillSnapshot()},
		BuildContent: func(ctx context.Context, item einoskill.Skill, _ string) (string, error) {
			return item.Content, ctx.Err()
		},
	})
}

func legacyInfo(spec *hosttool.Spec, err error) (*schema.ToolInfo, error) {
	if err != nil || spec == nil {
		return nil, err
	}
	info := &schema.ToolInfo{Name: spec.Name, Desc: spec.Description, Extra: spec.Metadata}
	if spec.InputSchema != nil {
		data, err := json.Marshal(spec.InputSchema)
		if err != nil {
			return nil, err
		}
		var input legacyjson.Schema
		if err = json.Unmarshal(data, &input); err != nil {
			return nil, err
		}
		info.ParamsOneOf = schema.NewParamsOneOfByJSONSchema(&input)
	}
	return info, nil
}

func legacyWorkspaceReadInfo(ctx context.Context, info *schema.ToolInfo) (*schema.ToolInfo, error) {
	if info == nil || info.Name != "read_file" {
		return nil, nil
	}
	params, err := info.ToJSONSchema()
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	var input jsonschema.Schema
	if err = json.Unmarshal(data, &input); err != nil {
		return nil, err
	}
	return legacyInfo(tools.LegacyWorkspaceReadInfo(ctx, &hosttool.Spec{Name: info.Name, Description: info.Desc, Metadata: info.Extra, InputSchema: &input}))
}

type hostAdapter struct {
	toolidentity.Native
	item hosttool.Tool
}

func (a hostAdapter) Info(ctx context.Context) (*schema.ToolInfo, error) {
	return legacyInfo(a.item.Info(ctx))
}

type hostText struct{ hostAdapter }
type hostPrepared struct {
	hostText
	harness.ToolArgumentPreparer
}

// Preparation and execution must see the very same call identity. Installed
// skills verify ownership before preparing an edit or disclosing its review.
func (t hostPrepared) PrepareToolArguments(ctx context.Context, raw string) (string, error) {
	ctx = interaction.WithToolCallID(ctx, compose.GetToolCallID(ctx))
	return t.ToolArgumentPreparer.PrepareToolArguments(ctx, raw)
}

type hostContent struct{ hostAdapter }
type remoteOrigin interface{ MCPOrigin() (string, string) }
type scopedOrigin interface {
	CredentialScope(string) (secrets.CredentialScope, error)
}
type remoteContent struct {
	hostContent
	remoteOrigin
}
type scopedContent struct {
	remoteContent
	scopedOrigin
}
type remoteText struct {
	hostText
	remoteOrigin
}
type scopedText struct {
	remoteText
	scopedOrigin
}

// HostTool keeps the original constructor identity and optional capabilities.
// A user-supplied tool name alone can never acquire builtin authorization.
func HostTool(item hosttool.Tool) tool.BaseTool {
	if item == nil {
		return nil
	}
	base := hostAdapter{Native: toolidentity.From(item), item: item}
	remote, _ := item.(remoteOrigin)
	scope, _ := item.(scopedOrigin)
	switch item.(type) {
	case hosttool.ContentTool:
		c := hostContent{base}
		if remote != nil {
			r := remoteContent{c, remote}
			if scope != nil {
				return scopedContent{r, scope}
			}
			return r
		}
		return c
	case hosttool.TextTool:
		t := hostText{base}
		if remote != nil {
			r := remoteText{t, remote}
			if scope != nil {
				return scopedText{r, scope}
			}
			return r
		}
		if preparer, ok := item.(harness.ToolArgumentPreparer); ok {
			return hostPrepared{t, preparer}
		}
		return t
	default:
		return nil
	}
}

// HostWorkspaceFactory binds the host workspace to a legacy engine run.
func HostWorkspaceFactory(ctx context.Context, req harness.RunRequest) ([]tool.BaseTool, func() error, error) {
	items, cleanup, err := tools.WorkspaceFactory(ctx, req)
	return HostTools(items), cleanup, err
}

func HostTools(items []hosttool.Tool) []tool.BaseTool {
	out := make([]tool.BaseTool, len(items))
	for i, item := range items {
		out[i] = HostTool(item)
	}
	return out
}

func (t hostText) DurableTaskWait() bool {
	wait, ok := t.item.(interface{ DurableTaskWait() bool })
	return ok && wait.DurableTaskWait()
}

func (t hostText) InvokableRun(ctx context.Context, raw string, _ ...tool.Option) (string, error) {
	ctx = interaction.WithToolCallID(ctx, compose.GetToolCallID(ctx))
	if t.DurableTaskWait() {
		if was, has, prior := tool.GetInterruptState[interaction.TaskWait](ctx); was {
			if !has {
				return "", harness.ErrTaskOriginConflict
			}
			ctx = interaction.WithPriorTaskWait(ctx, prior)
		}
	}
	text, err := t.item.(hosttool.TextTool).Run(ctx, raw)
	var wait *interaction.PendingTaskWait
	if t.DurableTaskWait() && errors.As(err, &wait) {
		return "", tool.StatefulInterrupt(ctx, &interaction.TaskWaitInterrupt{Wait: wait.Wait}, wait.Wait)
	}
	return text, err
}

type legacyContentError struct {
	cause  error
	result *schema.ToolResult
}

func (e legacyContentError) Error() string                          { return e.cause.Error() }
func (e legacyContentError) Unwrap() error                          { return e.cause }
func (e legacyContentError) EnhancedToolResult() *schema.ToolResult { return e.result }

func (t hostContent) InvokableRun(ctx context.Context, args *schema.ToolArgument, _ ...tool.Option) (*schema.ToolResult, error) {
	if args == nil {
		return nil, harness.ErrInvalidInput
	}
	ctx = interaction.WithToolCallID(ctx, compose.GetToolCallID(ctx))
	parts, err := t.item.(hosttool.ContentTool).RunContent(ctx, args.Text)
	if err != nil {
		if terminal, ok := err.(hosttool.ContentError); ok {
			if out, e := legacyContent(terminal.ToolContent()); e == nil {
				return nil, legacyContentError{err, out}
			}
		}
		return nil, err
	}
	return legacyContent(parts)
}

func legacyContent(parts []harness.Content) (*schema.ToolResult, error) {
	out := &schema.ToolResult{}
	for _, part := range parts {
		if part.Type == "image" && part.Data != "" && part.URI == "" && part.Asset == nil {
			out.Parts = append(out.Parts, schema.ToolOutputPart{Type: schema.ToolPartTypeImage, Image: &schema.ToolOutputImage{MessagePartCommon: schema.MessagePartCommon{MIMEType: part.MimeType, Base64Data: &part.Data}}})
			continue
		}
		projected, err := ProjectToolContent([]harness.Content{part})
		if err != nil {
			return nil, err
		}
		out.Parts = append(out.Parts, projected.Parts...)
	}
	return out, nil
}
