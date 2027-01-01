package guard

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/genai"
)

// Delegation identifies one started task in the parent runner. The trusted
// checkpoint carries the child separately. No child arguments, approvals
// or private results belong in the parent's state.
type Delegation struct {
	SessionID, RunID, RoleID, InvocationID, CallID string
	OperationID, Digest                            string
	Handoff                                        bool
}

type delegationResult struct {
	saved         Delegation
	text, preview string
}

func (d Delegation) seal() string {
	data, _ := json.Marshal(d)
	return digest(data)
}

func (g *Guard) operationContext(ctx context.Context, c call) context.Context {
	return interaction.WithPermissionProvenance(ctx, interaction.PermissionProvenance{RootID: g.cfg.Scope.RootBudgetID, RoleID: g.cfg.RoleID, OperationID: c.grant.OperationID})
}

// BindDelegation is called by the host tool factory before Runner.Run. Only
// its exact trusted adapter may leave a parent receipt open across attempts.
func (g *Guard) BindDelegation(item tool.Tool) {
	if item != nil && item.Name() == "task" && item.IsLongRunning() {
		g.delegation = item
	}
}

func (g *Guard) activeDelegation(ctx agent.Context) (*activeCall, error) {
	raw, ok := g.active.Load(ctx)
	if !ok {
		return nil, harness.ErrPermissionDenied
	}
	a := raw.(*activeCall)
	if !a.handoff || !a.claimed || a.paused || a.request.ToolCallID != ctx.FunctionCallID() || a.request.ToolName != "task" || a.identity == "" {
		return nil, harness.ErrPermissionDenied
	}
	return a, nil
}

// DelegationContext carries the counted parent admission into the role lease.
func (g *Guard) DelegationContext(ctx agent.Context) (context.Context, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	a, err := g.activeDelegation(ctx)
	if err != nil {
		return nil, err
	}
	return g.operationContext(ctx, a.call), nil
}

// PauseDelegation runs only after the role driver has suspended a child.
// A pending response with SkipSummarization is required even if this task
// itself was just approved in ADK's confirmation preprocessor.
func (g *Guard) PauseDelegation(ctx agent.Context, handoff bool) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	a, err := g.activeDelegation(ctx)
	if err != nil {
		return err
	}
	d := Delegation{SessionID: g.cfg.SessionID, RunID: g.cfg.RunID, RoleID: g.cfg.RoleID, InvocationID: ctx.InvocationID(), CallID: a.request.ToolCallID, OperationID: a.grant.OperationID, Digest: a.identity, Handoff: handoff}
	if d.InvocationID == "" || slices.ContainsFunc(g.suspended, func(old Delegation) bool { return old.CallID == d.CallID }) {
		return harness.ErrExecutionConflict
	}
	if err := ctx.State().Set("deerflow_delegation_"+d.Digest, d.seal()); err != nil {
		return err
	}
	if g.cfg.Ledger != nil {
		if err := g.cfg.Ledger.PauseTool(ctx, a.grant); err != nil {
			return err
		}
	}
	a.paused = true
	g.suspended = append(g.suspended, d)
	ctx.Actions().SkipSummarization = true
	return nil
}

func (g *Guard) Delegations() []Delegation {
	g.mu.Lock()
	defer g.mu.Unlock()
	result := slices.Clone(g.suspended)
	slices.SortFunc(result, func(a, b Delegation) int { return cmp.Compare(a.CallID, b.CallID) })
	return result
}

// ValidateDelegation is read-only. The role driver calls it before doing
// any work on a resumed child. Ingress repeats it before accepting a result.
func (g *Guard) ValidateDelegation(ctx context.Context, d Delegation) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c := g.cfg
	if g.delegation == nil || c.Sessions == nil || c.Prepare == nil || d.SessionID != c.SessionID || d.RunID != c.RunID || d.RoleID != c.RoleID || d.InvocationID == "" || d.CallID == "" || d.Digest == "" || (c.Ledger == nil) != (d.OperationID == "") {
		return fmt.Errorf("%w: delegation scope", harness.ErrTaskOriginConflict)
	}
	// The runtime validates role ownership and the paused operation in its
	// admission transaction. This is an additional stale-state check only.
	// ResumeTool rechecks the predecessor and attempt fence before settlement.
	if c.Ledger != nil && !c.Ledger.ToolStillPaused(ctx, d.OperationID) {
		return budget.ErrConflict
	}
	r, err := c.Sessions.Get(ctx, &session.GetRequest{AppName: c.AppName, UserID: c.UserID, SessionID: c.NativeSessionID})
	if err != nil {
		return err
	}
	s := r.Session
	if s == nil || s.AppName() != c.AppName || s.UserID() != c.UserID || s.ID() != c.NativeSessionID {
		return fmt.Errorf("%w: native role session", harness.ErrTaskOriginConflict)
	}
	v, err := s.State().Get("deerflow_delegation_" + d.Digest)
	if err != nil || v != d.seal() {
		return fmt.Errorf("%w: missing or changed handoff state", harness.ErrTaskOriginConflict)
	}
	var found, pending bool
	var argsDigest string
	for ev := range s.Events().All() {
		if ev.InvocationID != d.InvocationID || ev.Partial {
			continue
		}
		for fc := range ev.FunctionCalls() {
			if fc.ID != d.CallID {
				continue
			}
			if found || fc.Name != "task" || ev.Author == "user" || !slices.Contains(ev.LongRunningToolIDs, d.CallID) || (fc.Args["handoff"] != nil) != d.Handoff {
				return fmt.Errorf("%w: original task call", harness.ErrTaskOriginConflict)
			}
			data, err := json.Marshal(fc.Args)
			if err != nil {
				return err
			}
			req, err := c.Prepare(ctx, harness.PermissionRequest{SessionID: d.SessionID, RunID: d.RunID, ConfigVersion: c.ConfigVersion, ToolCallID: d.CallID, ToolName: "task", Arguments: data})
			if err != nil {
				return err
			}
			identity, err := g.callIdentity(ev.Author, ev.InvocationID, req)
			if err != nil || !req.TrustedBuiltin || identity != d.Digest {
				return fmt.Errorf("%w: changed task identity", harness.ErrTaskOriginConflict)
			}
			found = true
			argsDigest = digest(req.Arguments)
		}
		for fr := range ev.FunctionResponses() {
			if fr.ID != d.CallID {
				continue
			}
			if !found || fr.Name != "task" || ev.Author == "user" || pending {
				return fmt.Errorf("%w: out-of-order task response", harness.ErrTaskOriginConflict)
			}
			// The initial native approval placeholder is not yet a handoff.
			if fr.Response["status"] == "pending" && len(fr.Response) == 1 && ev.Actions.SkipSummarization {
				pending = true
			} else if _, ok := ev.Actions.RequestedToolConfirmations[d.CallID]; !ok {
				return fmt.Errorf("%w: unexpected task response", harness.ErrTaskOriginConflict)
			}
		}
	}
	if !found || !pending {
		return fmt.Errorf("%w: missing task suspension", harness.ErrTaskOriginConflict)
	}
	receipts, err := c.Receipts.ListToolReceipts(ctx, d.SessionID)
	if err != nil {
		return err
	}
	var started bool
	for _, receipt := range receipts {
		if receipt.SessionID != d.SessionID || receipt.RunID != d.RunID || receipt.ToolCallID != d.CallID {
			continue
		}
		if receipt.State == harness.ReceiptUncertain {
			return harness.ErrReconciliationRequired
		}
		if started || receipt.State != harness.ReceiptStarted || receipt.ToolName != "task" || receipt.ArgumentsDigest != argsDigest || receipt.ConfigVersion != c.ConfigVersion {
			return harness.ErrReceiptConflict
		}
		started = true
	}
	if !started {
		return harness.ErrReceiptConflict
	}
	return nil
}

// StageDelegation binds the response to the host's masked result. A client
// FunctionResponse alone must never settle a suspended delegation.
func (g *Guard) StageDelegation(d Delegation, text, preview string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.deliveries == nil {
		g.deliveries = map[string]delegationResult{}
	}
	if _, ok := g.deliveries[d.CallID]; ok {
		return harness.ErrExecutionConflict
	}
	g.deliveries[d.CallID] = delegationResult{saved: d, text: text, preview: preview}
	return nil
}

func (g *Guard) deliverDelegations(ctx agent.InvocationContext, msg *genai.Content) error {
	var deliveries []delegationResult
	seen := make(map[string]bool)
	for _, p := range msg.Parts {
		fr := p.FunctionResponse
		if fr == nil || fr.Name != "task" {
			continue
		}
		g.mu.Lock()
		result, ok := g.deliveries[fr.ID]
		g.mu.Unlock()
		if !ok || seen[fr.ID] || result.saved.InvocationID != ctx.InvocationID() || len(fr.Response) != 2 || fr.Response["status"] != "ready" || fr.Response["result"] != result.preview {
			return harness.ErrTaskOriginConflict
		}
		if err := g.ValidateDelegation(ctx, result.saved); err != nil {
			return err
		}
		deliveries = append(deliveries, result)
		seen[fr.ID] = true
	}
	for _, result := range deliveries {
		d := result.saved
		g.mu.Lock()
		_, ok := g.deliveries[d.CallID]
		delete(g.deliveries, d.CallID)
		g.mu.Unlock()
		if !ok {
			return harness.ErrExecutionConflict
		}
		c := call{identity: d.Digest, request: harness.PermissionRequest{SessionID: d.SessionID, RunID: d.RunID, ToolName: "task", ToolCallID: d.CallID}, content: []harness.Content{{Type: "text", Text: result.text}}}
		if err := g.reserveTool(ctx, &c, d.OperationID); err != nil {
			return err
		}
		cleanup := context.WithoutCancel(ctx)
		if err := errors.Join(g.settleTool(cleanup, c), g.emit(cleanup, c, "tool_end", "completed")); err != nil {
			return err
		}
	}
	return nil
}
