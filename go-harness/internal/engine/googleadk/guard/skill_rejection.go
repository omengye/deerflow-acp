package guard

import (
	"errors"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

// Never forward a proposal ID, private target, raw error or extension output
// after a rejection. The terminal receipt must have been persisted first.
func skillRejection(c call, err error) map[string]any {
	p, receipt := c.request, c.receipt
	if p.ToolName != "skill_manage" || !p.TrustedBuiltin || c.source != (Source{}) || p.MCPServer != "" || p.MCPTool != "" ||
		receipt == nil || !receipt.AgentRecoverable || receipt.State != harness.ReceiptNotExecuted {
		return nil
	}
	code := receipt.FailureCode
	if err != nil {
		var rejection interface{ SkillRejectionCode() string }
		if !errors.As(err, &rejection) {
			return nil
		}
		code = rejection.SkillRejectionCode()
	} else if code != "invalid_request" {
		return nil
	}
	var message string
	switch code {
	case "invalid_request":
		message = "Invalid skill candidate request."
	case "permission_denied":
		message = "The target is outside this agent's authorized skill scope."
	case "not_found":
		message = "Proposal is not available to this agent."
	case "conflict":
		message = "The candidate conflicts with the current skill. Refresh the skill before proposing a change."
	default:
		return nil
	}
	return map[string]any{"ok": false, "code": code, "error": message, "live_skill_changed": false}
}
