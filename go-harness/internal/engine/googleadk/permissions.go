package googleadk

import (
	"context"
	"encoding/json"
	"strings"
	"sync"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/toolconfirmation"
	"google.golang.org/genai"
)

// Host intents are keyed by original tool ID; the external wakeup address
// is ADK's separate confirmation ID. Never trust a caller-supplied decision.
type approval struct {
	CallID  string
	Intent  interaction.PermissionIntent
	Address string
}

type permissions struct {
	hooks   *interaction.ExecutionHooks
	mu      sync.Mutex
	pending map[string]approval
}

func (p *permissions) decide(ctx context.Context, req harness.PermissionRequest) (harness.PermissionDecision, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.hooks == nil || p.hooks.Broker == nil || req.ToolCallID == "" {
		return "", harness.ErrPermissionDenied
	}
	if old, ok := p.pending[req.ToolCallID]; ok {
		target, ok := p.hooks.Targets[old.Address]
		if !ok || old.Address == "" || target.IntentID != old.Intent.ID || target.IntentVersion != old.Intent.Version || target.GrantID == "" {
			return "", harness.ErrExecutionConflict
		}
		choice, err := p.hooks.Broker.ResolvePermission(ctx, req, old.Intent, target.GrantID)
		if err == nil && (choice == harness.AllowSecretRefresh) != (target.Decision == harness.AllowSecretRefresh) {
			return "", harness.ErrPermissionDenied
		}
		return choice, err
	}
	intent, err := p.hooks.Broker.PreparePermission(ctx, req)
	if err != nil {
		return "", err
	}
	if intent.ID == "" || intent.Version < 1 {
		return "", harness.ErrExecutionConflict
	}
	if policy, ok := p.hooks.Broker.(interaction.PolicyPermissionBroker); ok {
		choice, handled, err := policy.ResolvePolicyPermission(ctx, req, intent)
		if err != nil || handled {
			return choice, err
		}
	}
	p.pending[req.ToolCallID] = approval{CallID: req.ToolCallID, Intent: intent}
	return "", tool.ErrConfirmationRequired
}

func (p *permissions) response(saved []approval) (*genai.Content, error) {
	if p.hooks == nil || len(p.hooks.Targets) != len(saved) {
		return nil, harness.ErrExecutionConflict
	}
	m := &genai.Content{Role: genai.RoleUser}
	pending := make(map[string]approval, len(saved))
	addresses := make(map[string]bool, len(saved))
	intents := make(map[string]bool, len(saved))
	for _, a := range saved {
		target, ok := p.hooks.Targets[a.Address]
		if !ok || strings.TrimSpace(a.CallID) == "" || strings.TrimSpace(a.Address) == "" || strings.TrimSpace(a.Intent.ID) == "" || a.Intent.Version < 1 ||
			strings.TrimSpace(target.GrantID) == "" || target.IntentID != a.Intent.ID || target.IntentVersion != a.Intent.Version ||
			addresses[a.Address] || intents[a.Intent.ID] || pending[a.CallID].CallID != "" {
			return nil, harness.ErrExecutionConflict
		}
		addresses[a.Address], intents[a.Intent.ID] = true, true
		confirmed := false
		switch target.Decision {
		case harness.AllowOnce, harness.AllowAlways, harness.AllowSecretRefresh:
			confirmed = true
		case harness.RejectOnce, harness.RejectAlways:
		default:
			return nil, harness.ErrPermissionDenied
		}
		pending[a.CallID] = a
		m.Parts = append(m.Parts, &genai.Part{FunctionResponse: &genai.FunctionResponse{ID: a.Address, Name: toolconfirmation.FunctionCallName, Response: map[string]any{"confirmed": confirmed}}})
	}
	p.pending = pending
	return m, nil
}

func (p *permissions) requests(ev *session.Event, saved *checkpointData) error {
	if ev.Partial {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for fc := range ev.FunctionCalls() {
		if fc.Name != toolconfirmation.FunctionCallName {
			continue
		}
		call, err := toolconfirmation.OriginalCallFrom(fc)
		if err != nil || call == nil || fc.ID == "" || ev.InvocationID == "" {
			return harness.ErrCheckpointInvalid
		}
		a, ok := p.pending[call.ID]
		if !ok || a.Address != "" || (saved.Invocation != "" && ev.InvocationID != saved.Invocation) {
			return harness.ErrExecutionConflict
		}
		a.Address = fc.ID
		saved.Invocation = ev.InvocationID
		saved.Approvals = append(saved.Approvals, a)
		p.pending[call.ID] = a
	}
	return nil
}

func contract(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return digest(b), nil
}
