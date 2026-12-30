package harness

import "fmt"

type PermissionAuditPolicy struct {
	Days       int
	MaxRecords int
}

func (p PermissionAuditPolicy) Defaults() PermissionAuditPolicy {
	if p.Days == 0 {
		p.Days = 7
	}
	if p.MaxRecords == 0 {
		p.MaxRecords = 10000
	}
	return p
}

func (p PermissionAuditPolicy) Validate() error {
	if p.Days < 1 || p.Days > 30 {
		return fmt.Errorf("permission_audit_retention_days must be 1..30")
	}
	if p.MaxRecords < 1 || p.MaxRecords > 100000 {
		return fmt.Errorf("permission_audit_max_records must be 1..100000")
	}
	return nil
}

// PermissionMode is the default for new sessions, independent of hard tool limits.
type PermissionMode string

// BotChannelPolicy keeps the saved session setting separate from the effective
// ApprovalMode. Scope identifies the authenticated channel binding, if present.
type BotChannelPolicy struct {
	SessionApproval string `json:"sessionApproval"`
	Ceiling         string `json:"ceiling"`
	Scope           string `json:"scope,omitempty"`
}

func (x Session) PermissionScope() string {
	if x.BotChannel != nil {
		if x.BotChannel.Scope == "" {
			return "channel:bot"
		}
		return x.BotChannel.Scope
	}
	return x.AutomationScope
}

// EffectiveApproval controls prompting only. A team member must still pass
// tool/role filtering and the coordinator's live grant checks.
func (x Session) EffectiveApproval(mode PermissionMode) string {
	if x.TeamControlled() {
		if x.Team != nil && ValidApproval(x.Team.PermissionCeiling) {
			return x.Team.PermissionCeiling
		}
		return "deny"
	}
	if x.ApprovalMode == "" {
		return mode.DefaultApproval()
	}
	return x.ApprovalMode
}

const (
	PermissionModeAsk        PermissionMode = ApprovalAsk
	PermissionModeAuto       PermissionMode = ApprovalAuto
	PermissionModeFullAccess PermissionMode = ApprovalFullAccess
)

func ValidApproval(mode string) bool {
	return mode == ApprovalAsk || mode == ApprovalAuto || mode == ApprovalFullAccess
}
func (m PermissionMode) DefaultApproval() string {
	if ValidApproval(string(m)) {
		return string(m)
	}
	return ApprovalAuto
}

// LimitApproval is also used on queued work. A later upgrade cannot widen an
// admitted request. Unknown authority fails closed.
func LimitApproval(request, ceiling string) string {
	if !ValidApproval(request) || !ValidApproval(ceiling) {
		return ApprovalReadOnly
	}
	if request == ApprovalAsk || ceiling == ApprovalAsk {
		return ApprovalAsk
	}
	if request == ApprovalAuto || ceiling == ApprovalAuto {
		return ApprovalAuto
	}
	return ApprovalFullAccess
}

func (m PermissionMode) Validate() error {
	switch m {
	case "", PermissionModeFullAccess, PermissionModeAuto, PermissionModeAsk:
		return nil
	default:
		return fmt.Errorf("invalid permission mode %q", m)
	}
}

// PermissionPolicyVersion identifies the latest built-in approval rules.
// Execution contracts bind the revision applicable to their tools and mode.
const PermissionPolicyVersion = "trusted-builtins-v6-independent-review"

// RequiresPermission classifies an exact host-owned built-in identity. Engine
// callers must use RequiresToolPermission for tools from external sources.
func (m PermissionMode) RequiresPermission(name string) bool {
	switch m {
	case PermissionModeFullAccess:
		return false
	case PermissionModeAuto:
		switch name {
		case "skill", "skill_manage", "skill_inspect", "read_skill_file", "schedule_read",
			"ls", "list_directory", "read_file", "read_tool_output", "view_image",
			"search_files", "glob", "grep", "list_attachments", "read_attachment", "analyze_attachment",
			"search_memory", "get_memory_state", "history_search", "history_read", "task_note", "task", "task_status", "task_wait", "task_send", "web_search", "set_search_provider",
			"secret_read", "tool_search":
			return false
		}
		return true
	default:
		return true
	}
}

func (m PermissionMode) RequiresToolPermission(name string, trustedBuiltin bool) bool {
	if m == PermissionModeFullAccess {
		return false
	}
	return !trustedBuiltin || m.RequiresPermission(name)
}
