package guard

import (
	"encoding/json"
	"errors"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/toolconfirmation"
	"google.golang.org/genai"
)

// This binds the ADK resume address to the host call. No decision, secret,
// connection string or tool argument enters ADK session state here.
type pending struct {
	Definition, Source, Operation string
	Binding, Restore, Input       string `json:",omitempty"`
	Approved                      bool   `json:"-"`
	// Only an ingress-validated confirmation can restore tool visibility.
	// Never recover this capability from serialized session state.
	visible string
}

func confirmationScope(ctx agent.ReadonlyContext, name string, src Source) string {
	data, _ := json.Marshal([]any{ctx.AppName(), ctx.UserID(), ctx.SessionID(), ctx.InvocationID(), ctx.Branch(), ctx.AgentName(), name, src})
	return digest(data)
}

// Confirming allows ADK to find a pending function after a previously idle
// MCP connection was pinned or a host recipe was restored. The binding is
// valid only until beforeTool claims that specific confirmation.
func (g *Guard) Confirming(ctx agent.ReadonlyContext, name string, src Source) bool {
	if g == nil || src.Connection == "" || g.Err() != nil {
		return false
	}
	want := confirmationScope(ctx, name, src)
	found := false
	g.grants.Range(func(_, v any) bool {
		found = v.(pending).visible == want
		return !found
	})
	return found
}

func sourceKey(src Source) string {
	data, _ := json.Marshal(src)
	return digest(data)
}

func (o offer) accepts(definition string, src Source) bool {
	if o.definition != definition {
		return false
	}
	if o.source == sourceKey(src) {
		return true
	}
	// The first dispatch from an idle MCP catalog starts the endpoint.
	// Never erase a nonempty connection from the offer itself.
	src.Connection = ""
	return o.source == sourceKey(src)
}

func recoveryKey(src Source) string {
	if src.RestoreOrigin == "" {
		return ""
	}
	src.Connection, src.Binding = "", src.RestoreOrigin
	return sourceKey(src)
}

func (p pending) matches(src Source) bool {
	if p.Source == sourceKey(src) {
		return true
	}
	return p.Restore != "" && p.Binding != "" && p.Binding != digest([]byte(src.Binding)) && p.Restore == recoveryKey(src)
}

func (g *Guard) pause(ctx agent.Context, c call, definition string) error {
	if g.cfg.Ledger != nil {
		if err := g.cfg.Ledger.PauseTool(ctx, c.grant); err != nil {
			return g.fail(err)
		}
	}
	saved := pending{Definition: definition, Source: sourceKey(c.source), Operation: c.grant.OperationID, Restore: recoveryKey(c.source), Input: c.input}
	if saved.Restore != "" {
		saved.Binding = digest([]byte(c.source.Binding))
	}
	data, _ := json.Marshal(saved)
	if err := ctx.State().Set("deerflow_pending_"+c.identity, string(data)); err != nil {
		return g.fail(err)
	}
	if err := ctx.RequestConfirmation("Host authorization required", nil); err != nil {
		return g.fail(err)
	}
	return tool.ErrConfirmationRequired
}

func requirePending(receipts []harness.ToolReceipt, p harness.PermissionRequest) error {
	for _, r := range receipts {
		if r.SessionID != p.SessionID || r.RunID != p.RunID || r.ToolCallID != p.ToolCallID {
			continue
		}
		if r.ToolName != p.ToolName || r.ConfigVersion != p.ConfigVersion || r.ArgumentsDigest != digest(p.Arguments) {
			return harness.ErrReceiptConflict
		}
		switch r.State {
		case harness.ReceiptPending:
			return nil
		case harness.ReceiptStarted, harness.ReceiptUncertain:
			return harness.ErrReconciliationRequired
		default:
			return harness.ErrReceiptConflict
		}
	}
	return harness.ErrReceiptConflict
}

// Validate every confirmation before the Runner appends the user message.
// A function response is a wakeup, never authority to run the original tool.
func (g *Guard) ingress(ctx agent.InvocationContext, msg *genai.Content) (*genai.Content, error) {
	if err := g.Err(); err != nil {
		return nil, err
	}
	s := ctx.Session()
	if s == nil || s.AppName() != g.cfg.AppName || s.UserID() != g.cfg.UserID || s.ID() != g.cfg.NativeSessionID {
		return nil, g.fail(harness.ErrPermissionDenied)
	}
	// ADK's BeforeModel callback context cannot expose Session(). Capture
	// the actual runner session at the trusted invocation boundary instead.
	g.modelMu.Lock()
	g.native = s
	if msg != nil {
		g.promptInvocation = ctx.InvocationID()
	}
	g.modelMu.Unlock()
	if msg == nil {
		return nil, nil
	}
	var receipts []harness.ToolReceipt
	for _, part := range msg.Parts {
		if part == nil {
			return nil, g.fail(harness.ErrPermissionDenied)
		}
		res := part.FunctionResponse
		if res == nil || res.Name != toolconfirmation.FunctionCallName {
			continue
		}
		approved, ok := res.Response["confirmed"].(bool)
		if !ok || len(res.Response) != 1 || res.ID == "" {
			return nil, g.fail(harness.ErrPermissionDenied)
		}
		var original *genai.FunctionCall
		for event := range s.Events().All() {
			for fc := range event.FunctionCalls() {
				if fc.ID != res.ID {
					continue
				}
				if fc.Name != toolconfirmation.FunctionCallName || event.Author != ctx.Agent().Name() || event.InvocationID != ctx.InvocationID() || original != nil {
					return nil, g.fail(harness.ErrPermissionDenied)
				}
				var err error
				original, err = toolconfirmation.OriginalCallFrom(fc)
				if err != nil {
					return nil, g.fail(harness.ErrPermissionDenied)
				}
			}
		}
		if original == nil {
			return nil, g.fail(harness.ErrPermissionDenied)
		}
		if err := g.recoverArguments(ctx, res.ID, original); err != nil {
			return nil, g.fail(err)
		}
		c, err := g.call(agent.Promote(ctx), original.ID, original.Name, original.Args)
		if c.receipt != nil {
			return nil, g.fail(harness.ErrReceiptConflict)
		}
		removed := false
		if err == harness.ErrResourcesWaiting && c.request.ToolCallID != "" && ctx.Err() == nil && g.desktopGrantRemoved != nil {
			if hooks := interaction.FromContext(ctx); hooks != nil {
				target := hooks.Targets[res.ID]
				removed = target.GrantID != "" && target.IntentVersion > 0 && target.IntentID == c.request.RunID+"/"+c.request.ToolCallID &&
					target.MCPServer != "" && g.desktopGrantRemoved(target.MCPServer)
			}
		}
		if err != nil && !removed {
			return nil, g.fail(err)
		}
		if receipts == nil {
			receipts, err = g.cfg.Receipts.ListToolReceipts(ctx, g.cfg.SessionID)
			if err != nil {
				return nil, g.fail(err)
			}
		}
		if err := requirePending(receipts, c.request); err != nil {
			return nil, g.fail(err)
		}
		if removed {
			// The host settles this still-pending receipt and revokes the
			// grant atomically. Never authorize, dispatch or resume this call.
			c.receipt = &harness.ToolReceipt{State: harness.ReceiptNotExecuted, FailureCode: "permission", Error: harness.ErrResourcesWaiting.Error()}
			c.content = []harness.Content{{Type: "text", Text: c.receipt.Error}}
			return nil, g.fail(errors.Join(harness.ErrResourcesWaiting, g.emit(ctx, c, "tool_end", "failed")))
		}
		v, err := s.State().Get("deerflow_pending_" + c.identity)
		raw, _ := v.(string)
		var saved pending
		if err != nil || json.Unmarshal([]byte(raw), &saved) != nil || !saved.matches(c.source) || (saved.Operation == "") != (g.cfg.Ledger == nil) || (saved.Input != "" && saved.Input != c.input) {
			return nil, g.fail(harness.ErrResourcesWaiting)
		}
		choice, err := g.cfg.Authorize(ctx, c.request)
		if err != nil {
			return nil, g.fail(errors.Join(harness.ErrPermissionDenied, err))
		}
		if (approved && choice != harness.AllowOnce && choice != harness.AllowAlways) || (!approved && choice != harness.RejectOnce && choice != harness.RejectAlways) {
			return nil, g.fail(harness.ErrPermissionDenied)
		}
		saved.Approved = approved
		if c.source.Connection != "" {
			saved.visible = confirmationScope(agent.Promote(ctx), c.request.ToolName, c.source)
		}
		if _, duplicate := g.grants.LoadOrStore(c.identity, saved); duplicate {
			return nil, g.fail(harness.ErrReceiptConflict)
		}
	}
	return nil, g.fail(g.deliverDelegations(ctx, msg))
}
