package guard

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	acpclient "github.com/omengye/deerflow-acp/go-harness/internal/acp/client"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

// ACPJob is bound by the host after validation of the persisted worker
// recipe. A foreground tool cannot select a worker's reverse permission queue.
type ACPJob struct {
	Agent, Prompt  string
	WorkspaceReady func(context.Context, string) error
	Update         func(context.Context, json.RawMessage) error
	Finish         func(context.Context) error
	Permission     harness.PermissionHandler
}

// The fixed remote instruction needs no translation by a model. The ADK
// before-model hook supplies exactly one function call and its final result.
// ADK retains ownership of tool dispatch, confirmations and session events.
func (g *Guard) acpTurn(req *model.LLMRequest) (*model.LLMResponse, error) {
	job := g.cfg.ACP
	const name = "invoke_acp_agent"
	if job == nil || req.Tools[name] == nil || len(req.Tools) != 1 || job.Agent == "" || job.Prompt == "" || len(req.Contents) == 0 {
		return nil, g.fail(harness.ErrTaskOriginConflict)
	}
	id := "acp-" + g.cfg.RunID
	last := req.Contents[len(req.Contents)-1]
	if last == nil || len(last.Parts) != 1 || last.Parts[0] == nil {
		return nil, g.fail(harness.ErrTaskOriginConflict)
	}
	part := new(genai.Part)
	finish := genai.FinishReasonStop
	if reply := last.Parts[0].FunctionResponse; reply != nil {
		if reply.ID != id || reply.Name != name {
			return nil, g.fail(harness.ErrReceiptConflict)
		}
		if errText, hasErr := reply.Response["error"].(string); hasErr && errText != "" {
			return nil, g.fail(errors.New(errText))
		}
		text, ok := reply.Response["result"].(string)
		if !ok || text == "" {
			return nil, g.fail(harness.ErrPermissionDenied)
		}
		part.Text = text
	} else {
		if last.Role != genai.RoleUser || last.Parts[0].Text != job.Prompt {
			return nil, g.fail(harness.ErrTaskOriginConflict)
		}
		part.FunctionCall = &genai.FunctionCall{Name: name, ID: id, Args: map[string]any{"agent": job.Agent, "prompt": job.Prompt}}
	}
	return &model.LLMResponse{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{part}}, FinishReason: finish}, nil
}

func externalDecision(ctx context.Context, p harness.PermissionRequest, agentName string, permission harness.PermissionHandler, remote acpclient.PermissionRequest) (string, error) {
	if permission == nil {
		return "", nil
	}
	var call struct {
		ToolCallID string          `json:"toolCallId"`
		Title      string          `json:"title"`
		RawInput   json.RawMessage `json:"rawInput"`
	}
	if err := json.Unmarshal(remote.ToolCall, &call); err != nil {
		return "", err
	}
	if call.ToolCallID == "" || len(call.ToolCallID) > 256 || call.Title == "" || len(call.Title) > 128 || strings.ContainsAny(call.Title, "\r\n\x00") || len(call.RawInput) > 64<<10 {
		return "", harness.ErrInvalidInput
	}
	args := call.RawInput
	if !json.Valid(args) {
		args = json.RawMessage(`{}`)
	}
	choice, err := permission(ctx, harness.PermissionRequest{ID: p.ID + "/external/" + call.ToolCallID, SessionID: p.SessionID, RunID: p.RunID, ConfigVersion: p.ConfigVersion,
		ToolCallID: p.ToolCallID + "/" + call.ToolCallID, ToolName: "external_acp/" + agentName + "/" + call.Title, Arguments: args, ExternalACPParentID: p.ToolCallID, RequiresHuman: !json.Valid(call.RawInput)})
	if err != nil {
		return "", err
	}
	for _, opt := range remote.Options {
		if opt.Kind == string(choice) {
			return opt.OptionID, nil
		}
	}
	return "", nil
}

// InvokeACP accounts for the remote prompt separately from the local tool.
// A remote prompt is acknowledged only after its terminal receipt commits.
func (g *Guard) InvokeACP(ac agent.Context, ctx context.Context, p harness.PermissionRequest, args string, run func(context.Context, string) (string, error)) (string, error) {
	var input struct{ Agent, Prompt string }
	job := g.cfg.ACP
	if !p.TrustedBuiltin || p.ToolName != "invoke_acp_agent" || g.cfg.Ledger == nil || json.Unmarshal([]byte(args), &input) != nil || input.Agent == "" || job != nil && (job.Agent != input.Agent || job.Prompt != input.Prompt) {
		return "", harness.ErrPermissionDenied
	}
	raw, ok := g.active.Load(ac)
	if !ok || !raw.(*activeCall).claimed {
		return "", harness.ErrExecutionConflict
	}
	hash := digest([]byte(args))
	ledger := g.cfg.Ledger
	grant, err := ledger.ReserveModel(ctx, g.cfg.Scope, budget.ModelRequest{OperationID: rand.Text(), Digest: hash, InputTokens: budget.EstimatedTextTokens([]byte(args)) + 16})
	if err != nil {
		return "", g.fail(err)
	}
	if err = g.dispatch(ctx, grant); err != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		_, settle := ledger.Settle(cleanup, grant, budget.Settlement{Complete: true})
		return "", g.fail(errors.Join(err, settle))
	}
	var usage harness.Usage
	permission := g.cfg.Live
	if job != nil {
		permission = job.Permission
	}
	cb := acpclient.Callbacks{ParentRunID: p.RunID, ParentToolCallID: p.ToolCallID, ParentArgumentsSHA: hash,
		RegisterCompletion: func(complete func(context.Context) error) {
			g.mu.Lock()
			defer g.mu.Unlock()
			raw.(*activeCall).commit = complete
		},
		Usage: func(_ context.Context, u acpclient.Usage) error {
			usage = harness.Usage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens, TotalTokens: u.TotalTokens}
			return nil
		},
		Permission: func(_ context.Context, r acpclient.PermissionRequest) (string, error) {
			return externalDecision(ctx, p, input.Agent, permission, r)
		},
		Update: func(_ context.Context, data json.RawMessage) error {
			if job != nil {
				if err := job.Update(ctx, data); err != nil {
					return err
				}
			}
			u, err := acpclient.DecodeUpdate(data)
			if err != nil {
				return err
			}
			ev := harness.RunEvent{SessionID: p.SessionID, RunID: p.RunID, Kind: "tool_update", ToolCallID: p.ToolCallID, ToolName: p.ToolName, Status: "in_progress"}
			switch u.SessionUpdate {
			case "agent_message_chunk":
				if u.Content.Type != "text" && u.Content.Type != "resource_link" {
					return nil
				}
				u.Content.Text = secrets.MaskOutput(u.Content.Text)
				ev.Content = []harness.Content{u.Content}
			case "tool_call", "tool_call_update":
				title := []rune(strings.Join(strings.Fields(secrets.MaskOutput(u.Title)), " "))
				if len(title) > 160 {
					title = append(title[:159], '…')
				}
				if job == nil {
					ev.ExternalToolActivity = string(title)
				}
				ev.Content = []harness.Content{{Type: "text", Text: "External tool " + string(title) + ": " + u.Status}}
			default:
				return nil
			}
			return g.cfg.Emit(ctx, ev)
		}}
	if job != nil {
		cb.WorkspaceReady = job.WorkspaceReady
	}
	output, callErr := run(acpclient.WithCallbacks(ctx, cb), args)
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	var finishErr error
	if job != nil {
		finishErr = job.Finish(cleanup)
	}
	if usage.TotalTokens == 0 && usage.InputTokens+usage.OutputTokens == 0 {
		usage = harness.Usage{InputTokens: grant.InputTokens, OutputTokens: budget.EstimatedTextTokens([]byte(output)), Estimated: true}
		usage.TotalTokens = usage.InputTokens + usage.OutputTokens
	}
	charged, settleErr := ledger.Settle(cleanup, grant, budget.Settlement{Usage: usage, Complete: callErr == nil})
	if settleErr == nil {
		settleErr = g.cfg.Emit(cleanup, harness.RunEvent{SessionID: p.SessionID, RunID: p.RunID, Kind: "usage", Usage: &charged})
	}
	if err = errors.Join(finishErr, settleErr); err != nil {
		return "", g.fail(errors.Join(callErr, err))
	}
	return output, callErr
}
