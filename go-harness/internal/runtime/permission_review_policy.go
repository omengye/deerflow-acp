package runtime

import (
	"context"
	"database/sql"
	"slices"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
	pr "github.com/omengye/deerflow-acp/go-harness/internal/permissionreview"
)

type desktopAutoRunKey struct{}

func desktopAutoRun(ctx context.Context, run string) bool {
	return run != "" && ctx.Value(desktopAutoRunKey{}) == run && ctx.Value(workspaceApprovalsKey{}) == true
}

// Team decisions still go through the coordinator. Never transfer the local
// desktop's approvals to a member, a delegated role or a background session.
func teamAutoTool(x harness.Session, p harness.PermissionRequest) bool {
	return x.ApprovalMode == harness.ApprovalTeamTools && x.TeamDocumentAllowed(false) &&
		x.Team.PermissionCeiling == harness.ApprovalAuto && slices.Contains(x.Team.ExtraTools, p.ToolName) &&
		p.TrustedBuiltin && p.MCPServer == "" && p.MCPTool == "" && p.ExternalACPParentID == ""
}

func (s *Service) teamOutputSafe(x harness.Session, p harness.PermissionRequest, action harness.PermissionAction) bool {
	return teamAutoTool(x, p) && x.Team.ReadFile && s.outputSafe(x, p, action)
}

func (s *Service) outputSafe(x harness.Session, p harness.PermissionRequest, action harness.PermissionAction) bool {
	return p.ToolName == "present_files" && !p.OnceOnly && p.TrustedBuiltin && p.MCPServer == "" &&
		p.MCPTool == "" && p.ExternalACPParentID == "" && s.Assets != nil &&
		pr.Eligible(x, s.PermissionMode, p, action) && s.Assets.CanPresentLocally(x.CWD, p.Arguments)
}

func reviewDecision(verdict string) harness.PermissionDecision {
	switch verdict {
	case pr.Allow:
		return harness.AllowOnce
	case pr.Deny:
		return harness.RejectOnce
	}
	return ""
}

// Resolve while the current attempt and budget are live. An uncertain result
// falls through to the ordinary Eino checkpoint. Resume never calls the model.
func (a *executionAttempt) ResolvePolicyPermission(ctx context.Context, p harness.PermissionRequest, intent interaction.PermissionIntent) (harness.PermissionDecision, bool, error) {
	s, x := a.service, a.req.Session
	if x.Mode == "plan" || x.IsReadOnly() {
		return "", false, nil
	}
	if x.EffectiveApproval(s.PermissionMode) != harness.ApprovalAuto {
		return "", false, nil
	}
	p.ID = intent.ID
	action := permissionAction(s.PermissionRules, x, p)
	policy := permissionPolicyForAction(s.PermissionMode, action, x, p)
	eligible := pr.Eligible(x, s.PermissionMode, p, action)
	if eligible && p.ToolName == "delete_path" && (a.continuation || intent.RoleID != "" || !desktopAutoEligible(x) || !desktopAutoRun(ctx, a.req.RunID)) {
		eligible = false
	}
	localPresentation := eligible && p.ToolName == "present_files" && !a.continuation &&
		intent.RoleID == "" && desktopAutoEligible(x) && desktopAutoRun(ctx, a.req.RunID)
	if s.Reviews == nil && !localPresentation {
		return "", false, nil
	}
	if !eligible && policy.decision == "" || x.TeamControlled() && !eligible {
		return "", false, nil
	}
	if err := s.Coordinator.Authorize(x.ID, a.lease.OwnerID); err != nil {
		return "", false, err
	}
	if err := s.checkAutomation(ctx, x); err != nil {
		return "", false, err
	}
	if err := s.validateSessionRole(x); err != nil {
		return "", false, err
	}
	if a.continuation || intent.RoleID != "" {
		ctx = context.WithValue(ctx, workspaceApprovalsKey{}, false)
	}
	// Keep the existing session/workspace cache ahead of inference. No result
	// from the reviewer can create, refresh or revoke a remembered approval.
	var choice auditChoice
	decision, _, err := s.choosePermission(choice.ctx(ctx), a.lease.OwnerID, x, p, func(ctx context.Context, p harness.PermissionRequest) (harness.PermissionDecision, error) {
		if x.TeamControlled() && p.Risk == harness.RiskLow {
			// Only the bound coordinator may turn this assessment into a grant.
			return harness.PermissionCancelled, nil
		}
		if localPresentation && s.outputSafe(x, p, action) {
			pickAudit(ctx, "policy_allow")
			return harness.AllowOnce, nil
		}
		verdict, err := s.Reviews.review(ctx, a.req, p, reviewSource(x), intent.RoleID, s.PermissionRules)
		if err != nil {
			return "", err
		}
		if d := reviewDecision(verdict); d != "" && !x.TeamControlled() {
			pickAudit(ctx, "ai_review")
			return d, nil
		}
		// The coordinator must validate even an affirmative Team verdict.
		return harness.PermissionCancelled, nil
	})
	if err != nil || decision == harness.PermissionCancelled {
		return "", false, err
	}
	if decision != harness.AllowOnce && decision != harness.RejectOnce && decision != harness.AllowAlways && decision != harness.RejectAlways {
		return "", false, nil
	}
	if err = s.Coordinator.Authorize(x.ID, a.lease.OwnerID); err != nil {
		return "", false, err
	}
	s.CatalogMu.RLock()
	defer s.CatalogMu.RUnlock()
	if err = s.validateSessionRole(x); err != nil {
		return "", false, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	var grant PermissionGrant
	err = withExecutionTransaction(ctx, s.Store, func(tx *sql.Tx) error {
		if err := s.Store.checkAutomationTx(ctx, tx, x); err != nil {
			return err
		}
		var err error
		grant, err = s.Store.recordPermissionGrantTx(ctx, tx, a.lease, intent.ID, intent.Version, decision, true)
		if err != nil {
			return err
		}
		if err = auditGrantTx(ctx, tx, p, decision, choice, "ready"); err != nil {
			return err
		}
		_, err = s.Store.ValidatePermissionGrantTx(ctx, tx, a.lease, grant, p)
		return err
	})
	if err != nil {
		return "", false, err
	}
	a.grants[p.ToolCallID], a.requests[p.ToolCallID] = grant, p
	return decision, true, nil
}

// Live reverse ACP requests have no resumable grant. Each process request has
// a new identity, even if an external process repeats a previous tool call ID.
func (s *Service) reviewLiveHandler(req harness.RunRequest, next harness.PermissionHandler) harness.PermissionHandler {
	if s.Reviews == nil {
		return next
	}
	return func(ctx context.Context, p harness.PermissionRequest) (harness.PermissionDecision, error) {
		x := req.Session
		if pr.Eligible(x, s.PermissionMode, p, permissionAction(s.PermissionRules, x, p)) {
			verdict, err := s.Reviews.review(ctx, req, p, reviewSource(x), "", s.PermissionRules)
			if err != nil {
				return "", err
			}
			if x.TeamControlled() {
				p.ReviewDecision = verdict
			} else if d := reviewDecision(verdict); d != "" {
				pickAudit(ctx, "ai_review")
				if d == harness.AllowOnce {
					err = withExecutionTransaction(ctx, s.Store, func(tx *sql.Tx) error {
						if err := s.Store.checkAutomationTx(ctx, tx, x); err != nil {
							return err
						}
						return verifyReviewTx(ctx, tx, p)
					})
				}
				return d, err
			}
		}
		return resolveToolPermission(ctx, p, "", false, next)
	}
}

func (s *Service) BackgroundPermission(ctx context.Context, req harness.RunRequest, p harness.PermissionRequest) (harness.PermissionDecision, bool, error) {
	if d, ok := s.configuredPermission(req.Session, p); ok {
		choice := auditChoice{route: auditPolicyRoute(req.Session, d)}
		if _, rule := permissionMatch(s.PermissionRules, req.Session, p); rule != nil {
			choice.rule = rule.ID
		}
		return d, true, s.Store.auditLive(ctx, req.Session, p, d, choice, true)
	}
	if s.Reviews == nil || req.Session.TeamControlled() || !pr.Eligible(req.Session, s.PermissionMode, p, permissionAction(s.PermissionRules, req.Session, p)) {
		return "", false, nil
	}
	verdict, err := s.Reviews.review(ctx, req, p, "background", "", s.PermissionRules)
	d := reviewDecision(verdict)
	if d != "" && err == nil {
		err = s.Store.auditLive(ctx, req.Session, p, d, auditChoice{route: "ai_review"}, true)
	}
	return d, d != "", err
}

func (s *Service) BackgroundExternalAnswer(ctx context.Context, req harness.RunRequest, p harness.PermissionRequest, d harness.PermissionDecision) error {
	return s.Store.auditLive(ctx, req.Session, p, d, auditChoice{route: "human_review"}, true)
}

var _ interaction.PolicyPermissionBroker = (*executionAttempt)(nil)
