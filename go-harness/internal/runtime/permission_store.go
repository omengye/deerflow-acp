package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"sort"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
)

// Session-only choices belong to this connection. Keep a distinct namespace
// for binding-limited refreshes so they cannot match ordinary approvals.
type permissionKey struct {
	owner, session, workspace string
	version                   int64
	digest                    [sha256.Size]byte
	refresh                   bool
}

// canonicalRememberedRequest strips ephemeral timeout overrides on native shell
// commands so adjusting timeout_seconds/timeout does not invalidate an exact
// remembered grant for the identical command. Leave arguments untouched when no
// timeout field is present to preserve existing stored digests.
func canonicalRememberedRequest(p harness.PermissionRequest) harness.PermissionRequest {
	if !p.TrustedBuiltin || p.MCPServer != "" || p.ExternalACPParentID != "" || p.CanRefreshSecrets {
		return p
	}
	var timeoutField string
	switch p.ToolName {
	case "execute":
		timeoutField = "timeout_seconds"
	case "bash":
		timeoutField = "timeout"
	default:
		return p
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(p.Arguments, &fields) != nil || fields == nil {
		return p
	}
	rawTimeout, ok := fields[timeoutField]
	if !ok {
		return p
	}
	var secs int64
	if json.Unmarshal(rawTimeout, &secs) != nil {
		return p
	}
	delete(fields, timeoutField)
	normalized, err := json.Marshal(fields)
	if err != nil {
		return p
	}
	p.Arguments = normalized
	return p
}

func approvalKey(owner string, x harness.Session, p harness.PermissionRequest) (permissionKey, error) {
	// Call identifiers change across runs. Retain all authority-bearing fields,
	// including the tool origin, constructor identity and credential scope.
	p = canonicalRememberedRequest(p)
	p.ID, p.RunID, p.ToolCallID, p.SessionID = "", "", "", ""
	raw, err := json.Marshal([]any{x.ApprovalMode, x.PermissionScope(), p})
	if err != nil {
		return permissionKey{}, err
	}
	return permissionKey{owner, x.ID, x.CWD, x.ConfigVersion, sha256.Sum256(raw), p.CanRefreshSecrets}, nil
}

// A refresh grant is narrower than an unrestricted command: the output
// filter always limits writes to the bound keys, including on the first run.
func refreshBindings(x harness.Session, p harness.PermissionRequest, action harness.PermissionAction) map[string]string {
	if (x.ApprovalMode != harness.ApprovalAuto && x.ApprovalMode != harness.ApprovalAsk) || x.Mode == "plan" || x.TeamControlled() || x.IsReadOnly() ||
		action == harness.PermissionActionAsk || action == harness.PermissionActionDeny {
		return nil
	}
	bindings := secrets.RefreshBindings(p)
	if bindings == nil {
		return nil
	}
	if sensitive, _ := harness.IsSensitiveWorkspace(x.CWD); sensitive {
		return nil
	}
	return bindings
}

// Ask always binds the exact command. In Auto, only a command that would
// independently be low risk may reuse the same bindings across scripts.
func reusableRefreshCommand(x harness.Session, p harness.PermissionRequest) bool {
	if x.ApprovalMode != harness.ApprovalAuto {
		return false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(p.Arguments, &fields) != nil {
		return false
	}
	delete(fields, "secrets")
	delete(fields, "secret_out")
	p.Arguments, _ = json.Marshal(fields)
	return harness.ToolRisk(p, x.CWD, "") == harness.RiskLow
}

type permissionChoice struct {
	id, tool      string
	decision      harness.PermissionDecision
	operationKind string
	createdMS     int64
	command       CommandView
}

type pendingPermission struct {
	session   permissionKey
	workspace *workspacePermission
}

// Only the local preview request includes a screened, single-line command.
// Never send the arguments object, reference IDs or approval digest.
type RememberedPermission struct {
	ID            string                   `json:"id"`
	SessionID     string                   `json:"session_id,omitempty"`
	Workspace     string                   `json:"workspace,omitempty"`
	Tool          string                   `json:"tool"`
	Action        harness.PermissionAction `json:"action"`
	Scope         string                   `json:"scope,omitempty"`
	CreatedMS     int64                    `json:"created_ms,omitempty"`
	OperationKind string                   `json:"operation_kind,omitempty"`
	Command       *CommandView             `json:"command,omitempty"`
}

func (s *Service) RememberedPermissions(ctx context.Context) ([]RememberedPermission, error) {
	return s.rememberedPermissions(ctx, false)
}

func (s *Service) RememberedPermissionPreviews(ctx context.Context) ([]RememberedPermission, error) {
	return s.rememberedPermissions(ctx, true)
}

func (s *Service) rememberedPermissions(ctx context.Context, previews bool) ([]RememberedPermission, error) {
	list := make([]RememberedPermission, 0)
	if s.Store != nil {
		saved, err := s.workspacePermissions(ctx, previews)
		if err != nil {
			return nil, err
		}
		list = append(list, saved...)
	}
	firstSession := len(list)
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, choice := range s.decisions {
		if choice.decision == harness.AllowAlways || choice.decision == harness.AllowSecretRefresh {
			item := RememberedPermission{
				ID: choice.id, SessionID: key.session, Tool: choice.tool, Action: harness.PermissionActionAllow,
				CreatedMS: choice.createdMS, OperationKind: choice.operationKind,
			}
			if key.refresh {
				item.Scope = "secret_refresh"
			}
			if previews && commandTool(choice.tool) {
				item.Command = choice.command.summary()
			}
			list = append(list, item)
		}
	}
	sessions := list[firstSession:]
	sort.Slice(sessions, func(i, j int) bool {
		if sessions[i].CreatedMS != sessions[j].CreatedMS {
			return sessions[i].CreatedMS > sessions[j].CreatedMS
		}
		return sessions[i].ID < sessions[j].ID
	})
	return list, nil
}

// RevokePermissions removes one allowance or all allowances if id is empty.
// User rejections remain in force until the connection or configuration changes.
func (s *Service) RevokePermissions(ctx context.Context, id string) (bool, error) {
	removed := false
	if s.Store != nil {
		var err error
		removed, err = s.Store.revokeWorkspacePermissions(ctx, id)
		if err != nil {
			return false, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, choice := range s.decisions {
		if (choice.decision == harness.AllowAlways || choice.decision == harness.AllowSecretRefresh) && (id == "" || choice.id == id) {
			delete(s.decisions, key)
			removed = true
		}
	}
	return removed, nil
}

func (s *Service) clearDecisions(owner, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key := range s.decisions {
		if key.owner == owner && (id == "" || key.session == id) {
			delete(s.decisions, key)
		}
	}
}

// Only a fresh, interactive answer may populate the cache. In particular a
// concurrent revocation cannot be undone when a cache hit finishes.
func (s *Service) choosePermission(ctx context.Context, owner string, x harness.Session, p harness.PermissionRequest, approve harness.PermissionHandler) (harness.PermissionDecision, *pendingPermission, error) {
	if x.TeamControlled() {
		if err := s.validateSessionRole(x); err != nil {
			return harness.RejectOnce, nil, err
		}
	}
	action, rule := permissionMatch(s.PermissionRules, x, p)
	if choice, _ := ctx.Value(auditChoiceKey{}).(*auditChoice); choice != nil && rule != nil {
		choice.rule = rule.ID
	}
	if x.TeamControlled() {
		// Forward risk even in Full Access. The coordinator can tighten the
		// ceiling mid-run and must decide against its current, verified scope.
		p.Risk = x.ToolRisk(p, action)
		if x.EffectiveApproval(s.PermissionMode) == harness.ApprovalAuto && p.Risk == harness.RiskHigh && action != harness.PermissionActionAsk && action != harness.PermissionActionDeny {
			verdict, err := s.Reviews.previous(ctx, x, p)
			if err != nil {
				return harness.RejectOnce, nil, err
			}
			p.ReviewDecision = verdict
			if verdict == "" && s.teamOutputSafe(x, p, action) {
				p.Risk = harness.RiskLow
			}
		}
		p.TeamCanRemember = p.TrustedBuiltin && p.ExternalACPParentID == "" && canRememberCall(x, p, action)
	}
	policy := permissionPolicyForAction(s.PermissionMode, action, x, p)
	var remember *pendingPermission
	var workspace *workspacePermission
	decision := policy.decision
	pickAudit(ctx, auditPolicyRoute(x, decision))
	p.CanRefreshSecrets, p.CanRememberWorkspace = false, false
	var bindings map[string]string
	if decision == "" && !policy.cacheable {
		bindings = refreshBindings(x, p, action)
		p.CanRefreshSecrets = bindings != nil
	}
	if policy.cacheable || p.CanRefreshSecrets {
		identity := p
		if p.CanRefreshSecrets && reusableRefreshCommand(x, p) {
			// Canonicalize only the cache key. The approval, checkpoint and
			// execution receipt remain bound to the full original arguments.
			raw, err := json.Marshal(bindings)
			if err != nil {
				return "", nil, err
			}
			identity.Arguments = raw
		}
		key, err := approvalKey(owner, x, identity)
		if err != nil {
			return "", nil, err
		}
		s.mu.Lock()
		choice, found := s.decisions[key]
		s.mu.Unlock()
		if found {
			decision = choice.decision
			pickAudit(ctx, "session_grant")
		} else {
			remember = &pendingPermission{session: key}
			if approve != nil || x.AutomationScope != "" {
				workspace, err = s.workspacePermission(ctx, x, identity)
				if err != nil {
					return harness.RejectOnce, nil, err
				}
			}
			if workspace != nil {
				found, err = s.Store.hasWorkspacePermission(ctx, workspace)
				if err != nil {
					return harness.RejectOnce, nil, err
				}
				if found {
					// Do not copy this into the connection cache. A revocation
					// must take effect on the next call in every open session.
					remember = nil
					pickAudit(ctx, "workspace_grant")
					decision = harness.AllowAlways
					if p.CanRefreshSecrets {
						decision = harness.AllowSecretRefresh
					}
				} else {
					p.CanRememberWorkspace = ctx.Value(workspaceApprovalsKey{}) == true
				}
			}
		}
	} else {
		p.OnceOnly = true
	}
	decision, err := resolveToolPermission(ctx, p, decision, decision != "", approve)
	if err != nil {
		return "", nil, err
	}
	if ctx.Err() != nil {
		return harness.PermissionCancelled, nil, ctx.Err()
	}
	switch decision {
	case harness.AllowWorkspace, harness.AllowWorkspaceSecretRefresh:
		if !p.CanRememberWorkspace || remember == nil || workspace == nil ||
			(decision == harness.AllowWorkspaceSecretRefresh) != p.CanRefreshSecrets {
			return harness.RejectOnce, nil, harness.ErrPermissionDenied
		}
		remember.workspace = workspace
		decision = harness.AllowAlways
		if p.CanRefreshSecrets {
			decision = harness.AllowSecretRefresh
		}
	case harness.AllowSecretRefresh:
		if !p.CanRefreshSecrets {
			return harness.RejectOnce, nil, harness.ErrPermissionDenied
		}
	case harness.AllowAlways:
		if x.TeamControlled() {
			decision = harness.RejectOnce
		} else if !policy.cacheable {
			decision = harness.AllowOnce
		}
	case harness.RejectAlways:
		if !policy.cacheable {
			decision = harness.RejectOnce
		}
	case harness.AllowOnce, harness.RejectOnce, harness.PermissionCancelled:
	default:
		return harness.RejectOnce, nil, executionInvalid("invalid permission decision")
	}
	if x.Team != nil && decision == harness.AllowOnce {
		if err := s.validateSessionRole(x); err != nil {
			return harness.RejectOnce, nil, err
		}
	}
	return decision, remember, nil
}

func (s *Service) rememberPermission(ctx context.Context, key *pendingPermission, p harness.PermissionRequest, decision harness.PermissionDecision) error {
	if key == nil || decision != harness.AllowAlways && decision != harness.RejectAlways && decision != harness.AllowSecretRefresh {
		return nil
	}
	var operation string
	if decision == harness.AllowAlways && !key.session.refresh {
		operation = harness.RememberedOperation(p)
	}
	var view CommandView
	if decision != harness.RejectAlways && commandTool(p.ToolName) {
		view = displayCommand(p)
	}
	if key.workspace != nil {
		return s.Store.saveWorkspacePermission(ctx, key.workspace, operation, approvalCommand{Run: p.RunID, Call: p.ToolCallID, View: view})
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if s.decisions == nil {
		s.decisions = make(map[permissionKey]permissionChoice)
	}
	name := p.ToolName
	if p.MCPServer != "" && p.MCPTool != "" {
		name = "mcp:" + p.MCPServer + "/" + p.MCPTool
	}
	s.decisions[key.session] = permissionChoice{
		id: NewID(), tool: name, decision: decision, operationKind: operation, createdMS: time.Now().UnixMilli(), command: view,
	}
	return nil
}
