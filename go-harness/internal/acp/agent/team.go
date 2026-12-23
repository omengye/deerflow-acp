package agent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/acp/protocol"
	hr "github.com/omengye/deerflow-acp/go-harness/internal/runtime"
	"github.com/omengye/deerflow-acp/go-harness/internal/session"
)

const (
	teamCapabilities = "_deerflow/team/capabilities"
	teamResolve      = "_deerflow/team/resolve"
	teamBind         = "_deerflow/team/bind"
	teamBinding      = "_deerflow/team/binding"
	teamDiscard      = "_deerflow/team/discard"
)

var teamMethods = map[string]string{"capabilitiesMethod": teamCapabilities, "resolveMethod": teamResolve, "bindMethod": teamBind, "bindingMethod": teamBinding, "discardMethod": teamDiscard}

type teamMarker struct {
	ScopeID   string `json:"scopeId"`
	Kind      string `json:"executionKind"`
	RequestID string `json:"bindRequestId"`
	Proof     string `json:"ownerProof"`
}

func teamHash(raw []byte) string { return fmt.Sprintf("%x", sha256.Sum256(raw)) }
func marker(raw json.RawMessage) (*teamMarker, error) {
	var envelope struct {
		Meta struct {
			Deerflow struct {
				Team *teamMarker `json:"teamSession"`
			} `json:"deerflow"`
		} `json:"_meta"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, rpcError(protocol.InvalidParams, "invalid team marker")
	}
	m := envelope.Meta.Deerflow.Team
	if m != nil && (m.ScopeID == "" || len(m.ScopeID) > 128 || m.RequestID == "" || len(m.RequestID) > 128 || len(m.Proof) < 32 || len(m.Proof) > 256 || (m.Kind != "work" && m.Kind != "coordinate")) {
		return nil, rpcError(protocol.InvalidParams, "invalid team session")
	}
	return m, nil
}

func (m *teamMarker) matches(b *harness.TeamBinding) bool {
	return b != nil && m != nil && m.ScopeID == b.ScopeID && m.Kind == b.ExecutionKind && m.RequestID == b.RequestID && teamHash([]byte(m.Proof)) == b.OwnerDigest
}
func teamSessionMeta(x harness.Session) map[string]any {
	return map[string]any{"scopeId": x.Team.ScopeID, "executionKind": x.Team.ExecutionKind, "bindRequestId": x.Team.RequestID, "configVersion": x.ConfigVersion, "managed": true, "bound": x.Team.BindingID != ""}
}

// Team owns a single reserved resource. Extra catalogs are HTTP-only,
// subject to the daemon's transport policy, and pinned with that resource.
func validTeamResources(kind string, servers []harness.MCPServer) bool {
	if kind == "coordinate" {
		return len(servers) == 0
	}
	seen := make(map[string]bool, len(servers))
	for _, s := range servers {
		key := strings.ToLower(s.Name)
		if key == "" || seen[key] || key == "agent-team" && s.Name != key ||
			key != "agent-team" && (s.Transport != "http" || strings.ContainsAny(s.Name, "/\\") || len(s.Headers) != 0) {
			return false
		}
		seen[key] = true
	}
	return kind == "work" && seen["agent-team"]
}

func (a *Agent) createSession(ctx context.Context, raw json.RawMessage, cwd string, servers []harness.MCPServer, additional int) (harness.Session, error) {
	var empty harness.Session
	m, err := marker(raw)
	if err != nil {
		return empty, err
	}
	if m == nil {
		if a.localACP && a.v2Bridge.Load() {
			ctx = hr.WithWorkspaceApprovals(ctx)
		}
		return a.service.NewSession(ctx, a.owner, cwd, servers...)
	}
	if additional != 0 || !validTeamResources(m.Kind, servers) {
		return empty, harness.ErrPermissionDenied
	}
	identity := fmt.Sprintf("%x", resourceHash(servers))
	x, err := a.service.Store.TeamScope(ctx, m.ScopeID)
	if err == nil {
		normalized, e := session.NormalizeWorkspace(cwd)
		if e != nil || !session.SameWorkspace(x.CWD, normalized) || !m.matches(x.Team) || x.Team.ResourceIdentity != identity {
			return empty, harness.ErrPermissionDenied
		}
		if a.service.Coordinator.Authorize(x.ID, a.owner) == nil {
			return x, nil
		}
		return a.service.Load(ctx, a.owner, x.ID, cwd, false, nil, servers...)
	}
	if !errors.Is(err, harness.ErrNotFound) {
		return empty, err
	}
	b := &harness.TeamBinding{ExecutionKind: m.Kind, ScopeID: m.ScopeID, RequestID: m.RequestID, OwnerDigest: teamHash([]byte(m.Proof)), ResourceIdentity: identity}
	return a.service.NewManagedSession(ctx, a.owner, cwd, b, servers...)
}
func (a *Agent) checkTeamAttachment(ctx context.Context, raw json.RawMessage, id string, servers []harness.MCPServer, additional int) error {
	x, err := a.service.Store.Session(ctx, id)
	if err != nil {
		return err
	}
	m, err := marker(raw)
	if err != nil {
		return err
	}
	if x.Team == nil && m == nil {
		return nil
	}
	if additional != 0 || !m.matches(x.Team) || x.Team.ResourceIdentity != fmt.Sprintf("%x", resourceHash(servers)) {
		return harness.ErrPermissionDenied
	}
	return nil
}

func teamEffective(x harness.Session) map[string]any {
	b := x.Team
	return map[string]any{"nodeId": b.NodeID, "workspaceKey": b.WorkspaceKey, "role": x.Role, "roleRevision": x.RoleRevision, "toolPolicyDigest": b.ToolPolicyDigest, "skillPolicyDigest": b.SkillPolicyDigest, "modelSettings": b.ModelSettings, "model": x.Model, "modelSource": x.ModelSource, "reasoningEffort": x.ReasoningEffort, "effortSource": x.EffortSource, "routeRevision": x.RouteRevision, "thinkingMode": x.ThinkingMode, "approvalMode": x.ApprovalMode, "executionKind": b.ExecutionKind, "stepPurpose": b.StepPurpose, "artifactRevision": b.ArtifactRevision, "subagents": x.Subagents}
}
func (a *Agent) teamRequest(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	switch method {
	case teamCapabilities, teamResolve:
		var p struct {
			CWD        string             `json:"cwd"`
			Selections []hr.TeamSelection `json:"selections"`
		}
		if err := decode(raw, &p); err != nil {
			return nil, err
		}
		if method == teamCapabilities {
			return a.service.TeamCapabilities(p.CWD)
		}
		if len(p.Selections) == 0 || len(p.Selections) > 16 {
			return nil, rpcError(protocol.InvalidParams, "1..16 selections required")
		}
		a.service.CatalogMu.RLock()
		defer a.service.CatalogMu.RUnlock()
		items := make([]map[string]any, 0, len(p.Selections))
		for _, selection := range p.Selections {
			x, err := a.service.ResolveTeam(p.CWD, selection)
			if err != nil {
				items = append(items, map[string]any{"error": map[string]any{"kind": "invalid_selection", "message": err.Error(), "retryable": false}})
				continue
			}
			item := map[string]any{"effectiveConfig": teamEffective(x), "planDigest": x.Team.PlanDigest, "purposes": selection.Purposes}
			if selection.Inherit {
				b := x.Team
				item["roleGrant"] = map[string]any{"readWorkspace": b.ReadWorkspace, "writeDirectories": b.WriteDirectories, "webTools": b.WebTools, "extraTools": b.ExtraTools, "mcpServers": b.MCPServers}
			}
			items = append(items, item)
		}
		return map[string]any{"items": items}, nil
	case teamBind:
		var p hr.TeamBindRequest
		if err := decode(raw, &p); err != nil {
			return nil, err
		}
		x, err := a.service.BindTeam(ctx, a.owner, p)
		if err != nil {
			return nil, err
		}
		return a.teamBindingResult(x), nil
	case teamDiscard:
		var p struct {
			teamMarker
			SessionID string `json:"sessionId"`
		}
		if err := decode(raw, &p); err != nil {
			return nil, err
		}
		x, err := a.service.Store.Session(ctx, p.SessionID)
		if err != nil || !p.matches(x.Team) || p.Kind != x.Team.ExecutionKind {
			return nil, harness.ErrPermissionDenied
		}
		if err := a.service.DiscardUnusedTeamSession(ctx, a.owner, x.ID); err != nil {
			return nil, err
		}
		a.stopSessionUpdates(x.ID)
		a.clearSubagents(x.ID)
		return map[string]any{"discarded": true, "sessionId": x.ID}, nil
	case teamBinding:
		var p struct {
			ScopeID   string `json:"scopeId"`
			SessionID string `json:"sessionId"`
			RequestID string `json:"bindRequestId"`
			Proof     string `json:"ownerProof"`
		}
		if err := decode(raw, &p); err != nil {
			return nil, err
		}
		x, err := a.service.Store.TeamScope(ctx, p.ScopeID)
		if err != nil {
			return nil, err
		}
		if x.Team == nil || x.Team.OwnerDigest != teamHash([]byte(p.Proof)) || p.RequestID == "" && p.SessionID == "" || p.RequestID != "" && x.Team.RequestID != p.RequestID || p.SessionID != "" && x.ID != p.SessionID {
			return nil, harness.ErrPermissionDenied
		}
		return a.teamBindingResult(x), nil
	}
	return nil, rpcError(protocol.MethodNotFound, strings.TrimSpace(method))
}
func (a *Agent) teamBindingResult(x harness.Session) map[string]any {
	b := x.Team
	return map[string]any{"sessionId": x.ID, "scopeId": b.ScopeID, "configVersion": x.ConfigVersion, "bindingId": b.BindingID, "bindingDigest": b.BindingDigest, "resourceIdentity": b.ResourceIdentity, "planDigest": b.PlanDigest, "effectiveConfig": teamEffective(x), "valid": a.service.TeamBindingValid(x), "teamSession": teamSessionMeta(x)}
}
