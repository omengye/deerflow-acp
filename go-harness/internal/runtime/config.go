package runtime

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

// ConfigSettings must be installed before the service is shared with clients.
// Model identifiers use the host's configured provider and credentials.
type ConfigSettings struct {
	Models                []harness.ConfigValue
	ModelReasoningEfforts map[string][]string
	ModelThinking         map[string]harness.ThinkingConfig
	EnableSubagents       bool
	DefaultSubagents      bool
}

func (s *Service) modelOptions() []harness.ConfigValue {
	models := s.currentModels()
	var options []harness.ConfigValue
	seen := make(map[string]bool)
	for _, option := range models.Models {
		if option.Value == "" || seen[option.Value] {
			continue
		}
		seen[option.Value] = true
		if option.Name == "" {
			option.Name = option.Value
		}
		options = append(options, option)
	}
	if models.DefaultModel != "" && !seen[models.DefaultModel] {
		options = append(options, harness.ConfigValue{Value: models.DefaultModel, Name: models.DefaultModel})
	}
	return options
}

func (s *Service) ConfigOptions(x harness.Session) []harness.ConfigOption {
	state := s.currentModels()
	options := make([]harness.ConfigOption, 0, 3)
	if models := s.modelOptions(); len(models) > 0 {
		option := harness.ConfigOption{ID: "model", Name: "Model", Category: "model", Type: "select", CurrentValue: x.Model, Options: models}
		// Optional discovery metadata avoids creating one probe session per model.
		// The live thought_level option remains authoritative for setting values.
		capabilities := make(map[string][]string, len(models))
		thinking := make(map[string]bool, len(models))
		availability := make(map[string]string, len(models))
		suppliers := make(map[string]*harness.ModelSupplier)
		for _, model := range models {
			capabilities[model.Value] = append([]string{}, state.ModelReasoningEfforts[model.Value]...)
			thinking[model.Value] = state.ModelThinking[model.Value].SupportsSwitch()
			availability[model.Value] = state.ModelThinking[model.Value].Availability()
			if model.Supplier != nil {
				suppliers[model.Value] = model.Supplier
			}
		}
		option.Meta = map[string]any{"deerflow": map[string]any{
			"reasoningEfforts":     capabilities,
			"thinkingModes":        thinking,
			"thinkingAvailability": availability,
			"modelSuppliers":       suppliers,
		}}
		options = append(options, option)
	}
	if state.ModelThinking[x.Model].SupportsSwitch() {
		current := x.ThinkingMode
		if current == "" {
			current = "default"
		}
		description := "Enable or disable thinking independently of reasoning effort. Model default removes the override."
		if state.ModelThinking[x.Model].Parameter == "reasoning_effort" {
			description = "This endpoint shares reasoning_effort for mode and effort. Select an explicit effort before turning thinking on; off sends none without discarding the saved effort."
		}
		options = append(options, harness.ConfigOption{ID: "thinking_enabled", Name: "Thinking mode", Description: description, Type: "select", CurrentValue: current, Options: []harness.ConfigValue{
			{Value: "default", Name: "Model default"}, {Value: "on", Name: "On"}, {Value: "off", Name: "Off"},
		}})
	}
	if efforts := state.ModelReasoningEfforts[x.Model]; len(efforts) > 0 {
		choices := []harness.ConfigValue{{Value: "default", Name: "Default", Description: "Use the model provider's default reasoning settings."}}
		for _, effort := range efforts {
			choices = append(choices, harness.ConfigValue{Value: effort, Name: effort})
		}
		current := x.ReasoningEffort
		if current == "" {
			current = "default"
		}
		options = append(options, harness.ConfigOption{ID: "reasoning_effort", Name: "Reasoning effort", Category: "thought_level", Type: "select", CurrentValue: current, Options: choices})
	}
	approval := x.ApprovalMode
	if approval == "" {
		approval = harness.ApprovalAuto
	}
	options = append(options, harness.ConfigOption{ID: "approval", Name: "Tool approval", Type: "select", CurrentValue: approval, Options: []harness.ConfigValue{
		{Value: harness.ApprovalAsk, Name: "Ask", Description: "Ask before calls without a remembered approval."},
		{Value: harness.ApprovalAuto, Name: "Auto", Description: "Confirm high-risk operations; allow ordinary shell commands."},
		{Value: harness.ApprovalFullAccess, Name: "Full Access", Description: "Run allowed tools without confirmation."},
	}})
	if x.TeamControlled() || x.AutomationScope != "" {
		// Managed sessions can report their current value but cannot change the source.
		options[len(options)-1].Options = []harness.ConfigValue{{Value: approval, Name: approval}}
	}
	if s.Settings.EnableSubagents {
		value := "off"
		if x.Subagents {
			value = "on"
		}
		options = append(options, harness.ConfigOption{ID: "subagent", Name: "Subagents", Type: "select", CurrentValue: value, Options: []harness.ConfigValue{{Value: "on", Name: "Enabled"}, {Value: "off", Name: "Disabled"}}})
	}
	if resolver, ok := s.Engine.(harness.SessionResolver); ok && x.Team == nil {
		current := x.Role
		if current == "" {
			current = "@none"
		}
		roles := resolver.SessionRoles(false)
		values := []harness.ConfigValue{{Value: "@none", Name: "No role"}}
		for _, r := range roles {
			values = append(values, harness.ConfigValue{Value: r.Value, Name: r.Value, Description: r.Description})
		}
		options = append(options, harness.ConfigOption{ID: "role", Name: "Role", Type: "select", CurrentValue: current, Options: values, Meta: map[string]any{"deerflow": map[string]any{"roleMeta": roles}}})
	}
	return options
}

// SetAutomationApproval is the only way to bind a channel or scheduler policy.
// Avoid bumping the config version on each message with an unchanged policy.
func (s *Service) SetAutomationApproval(ctx context.Context, owner, id, scope, mode string, readOnly bool) error {
	if scope == "" || !harness.ValidApproval(mode) {
		return harness.ErrInvalidInput
	}
	ctx, release, err := s.Coordinator.Begin(ctx, id, owner)
	if err != nil {
		return err
	}
	defer release()
	if err = s.recoverIdleExecution(ctx, id, ""); err != nil {
		return err
	}
	if err = s.Store.requireNoWaitingExecution(ctx, id); err != nil {
		return err
	}
	x, err := s.Store.Session(ctx, id)
	if err != nil {
		return err
	}
	if x.TeamControlled() {
		return harness.ErrPermissionDenied
	}
	if x.AutomationScope == scope && x.ApprovalMode == mode && x.ReadOnly == readOnly {
		return nil
	}
	x.AutomationScope, x.ApprovalMode, x.ReadOnly = scope, mode, readOnly
	x.ConfigVersion++
	if err = s.Store.SaveConfig(ctx, x); err != nil {
		return err
	}
	s.clearDecisions(owner, id)
	return nil
}

func (s *Service) SetConfigOption(ctx context.Context, owner, id, key, value string) ([]harness.ConfigOption, error) {
	ctx, release, err := s.Coordinator.Begin(ctx, id, owner)
	if err != nil {
		return nil, err
	}
	defer release()
	if err = s.recoverIdleExecution(ctx, id, ""); err != nil {
		return nil, err
	}
	if err = s.Store.requireNoWaitingExecution(ctx, id); err != nil {
		return nil, err
	}
	x, err := s.Store.Session(ctx, id)
	if err != nil {
		return nil, err
	}
	if key == "approval" && x.AutomationScope != "" {
		return nil, fmt.Errorf("%w: change this approval mode in the channel or scheduled task settings", harness.ErrPermissionDenied)
	}
	if x.Team != nil {
		return nil, harness.ErrPermissionDenied
	}
	valid := false
	for _, option := range s.ConfigOptions(x) {
		if option.ID == key {
			for _, choice := range option.Options {
				if choice.Value == value {
					valid = true
					break
				}
			}
			break
		}
	}
	if !valid {
		return nil, fmt.Errorf("%w: unknown configuration option or value", harness.ErrInvalidInput)
	}
	state := s.currentModels()
	switch key {
	case "role":
		x.Role = value
		if value == "@none" {
			x.Role = ""
		}
	case "model":
		x.ModelOverride = value
		x.Model = value
		if !harness.ThinkingModeAllowed(state.ModelThinking[value], x.ThinkingMode) {
			x.ThinkingMode = ""
		}
		if !harness.ReasoningEffortAllowed(state.ModelReasoningEfforts[value], x.ReasoningEffort) {
			x.ReasoningEffort = ""
		}
		if err := state.ModelThinking[value].ValidateSelection(x.ThinkingMode, x.ReasoningEffort); err != nil {
			x.ThinkingMode = ""
		}
	case "thinking_enabled":
		x.ThinkingMode = value
		if value == "default" {
			x.ThinkingMode = ""
		}
	case "reasoning_effort":
		x.ReasoningEffort = value
		if value == "default" {
			x.ReasoningEffort = ""
		}
		x.EffortOverride = x.ReasoningEffort
	case "approval":
		x.ApprovalMode = value
	case "subagent":
		x.Subagents = value == "on"
	}
	if key == "role" || key == "model" || key == "reasoning_effort" {
		if resolver, ok := s.Engine.(harness.SessionResolver); ok {
			if key == "model" && x.ReasoningEffort == "" {
				x.EffortOverride = ""
			}
			x, err = resolver.ResolveSession(x)
			if err != nil {
				return nil, err
			}
		}
	}
	if err := state.ModelThinking[x.Model].ValidateSelection(x.ThinkingMode, x.ReasoningEffort); err != nil {
		return nil, fmt.Errorf("%w: %v", harness.ErrInvalidInput, err)
	}
	x.ConfigVersion++
	if err = s.Store.SaveConfig(ctx, x); err != nil {
		return nil, err
	}
	s.clearDecisions(owner, id)
	return s.ConfigOptions(x), nil
}

// Permission policy is applied before cached user choices. MCP annotations and
// namespaced tool names cannot impersonate these reserved built-in local tools.
func configuredPermission(x harness.Session, p harness.PermissionRequest) (harness.PermissionDecision, bool) {
	if !x.TeamControlled() && (x.Mode == "plan" || x.IsReadOnly()) {
		if !p.TrustedBuiltin {
			return harness.RejectOnce, true
		}
		switch p.ToolName {
		case "read_file", "read_tool_output", "read_attachment", "analyze_attachment", "list_attachments", "list_directory", "search_files", "skill", "skill_inspect", "read_skill_file", "view_image", "search_memory", "task_status", "task_wait", "schedule_read", "secret_read":
			return harness.AllowOnce, true
		default:
			return harness.RejectOnce, true
		}
	}
	if x.TeamControlled() {
		if p.TrustedBuiltin {
			switch p.ToolName {
			case "read_file", "list_directory", "search_files", "ls", "glob", "grep":
				if x.Team != nil {
					if !x.Team.ReadWorkspace {
						return harness.RejectOnce, true
					}
					return "", false
				}
				return harness.AllowOnce, true
			case "write_file", "edit_file", "str_replace":
				if x.Mode == "plan" {
					return harness.RejectOnce, true
				}
				return "", false
			}
		} else if x.Mode != "plan" && p.MCPServer == "agent-team" {
			switch p.MCPTool {
			case "submit_verdict":
				if x.Team != nil && (x.Team.StepPurpose == "review" || x.Team.StepPurpose == "fact_check") {
					return "", false
				}
				return harness.RejectOnce, true
			case "send_member", "read_team_context", "read_team_result":
				return "", false // the scoped coordinator grants one-use access
			}
		}
		// Built-in workspace reads stay available after a task returns to review.
		if x.ApprovalMode == harness.ApprovalTeamTools && x.Mode != "plan" {
			return "", false
		}
		return harness.RejectOnce, true
	}
	return "", false
}

// An empty decision requests a prompt. Only an ordinary policy miss can
// reuse a connection decision. A forced prompt is always one-use.
type permissionPolicy struct {
	decision  harness.PermissionDecision
	cacheable bool
}

// Team members can use two built-in front ends for the same shell. Enforce
// host restrictions across both names without transferring allow rules.
func permissionAction(rules harness.PermissionRuleSet, x harness.Session, p harness.PermissionRequest) harness.PermissionAction {
	action, _ := permissionMatch(rules, x, p)
	return action
}
func permissionMatch(rules harness.PermissionRuleSet, x harness.Session, p harness.PermissionRequest) (harness.PermissionAction, *harness.PermissionRule) {
	action, rule, _ := rules.Evaluate(p, x.CWD)
	if (!x.TeamControlled() && !x.UsesSessionApproval()) || !p.TrustedBuiltin || action == harness.PermissionActionDeny {
		return action, rule
	}
	switch p.ToolName {
	case "bash":
		p.ToolName = "execute"
	case "execute":
		p.ToolName = "bash"
	default:
		return action, rule
	}
	if other, match, _ := rules.Evaluate(p, x.CWD); other == harness.PermissionActionDeny || other == harness.PermissionActionAsk {
		return other, match
	}
	return action, rule
}

func evaluatePermissionPolicy(mode harness.PermissionMode, rules harness.PermissionRuleSet, x harness.Session, p harness.PermissionRequest) permissionPolicy {
	return permissionPolicyForAction(mode, permissionAction(rules, x, p), x, p)
}

// Forced prompts and sensitive credentials never become permanent approvals.
func canRememberCall(x harness.Session, p harness.PermissionRequest, action harness.PermissionAction) bool {
	if p.OnceOnly || p.RequiresHuman || p.CredentialScope != nil || p.CredentialTarget != "" ||
		harness.ExplicitApproval(p) || x.Mode == "plan" ||
		action == harness.PermissionActionAsk || action == harness.PermissionActionDeny {
		return false
	}
	sensitive, _ := harness.IsSensitiveWorkspace(x.CWD)
	return !sensitive
}

func permissionPolicyForAction(mode harness.PermissionMode, action harness.PermissionAction, x harness.Session, p harness.PermissionRequest) permissionPolicy {
	if action == harness.PermissionActionDeny {
		return permissionPolicy{decision: harness.RejectOnce}
	}
	base, _ := configuredPermission(x, p)
	if ((x.Mode == "plan" || x.IsReadOnly()) && (!x.UsesSessionApproval() || base == harness.RejectOnce)) || x.TeamControlled() {
		if action == harness.PermissionActionAsk && base == harness.AllowOnce {
			return permissionPolicy{}
		}
		return permissionPolicy{decision: base}
	}
	// An automatic decision never creates a remembered grant.
	approval := x.ApprovalMode
	if approval == "" {
		approval = mode.DefaultApproval()
	}
	switch approval {
	case harness.ApprovalFullAccess:
		return permissionPolicy{decision: harness.AllowOnce}
	case harness.ApprovalAuto:
		if harness.ToolRisk(p, x.CWD, action) == harness.RiskLow {
			return permissionPolicy{decision: harness.AllowOnce}
		}
	case harness.ApprovalAsk:
	default:
		return permissionPolicy{decision: harness.RejectOnce}
	}
	return permissionPolicy{cacheable: canRememberCall(x, p, action)}
}

func (s *Service) configuredPermission(x harness.Session, p harness.PermissionRequest) (harness.PermissionDecision, bool) {
	policy := evaluatePermissionPolicy(s.PermissionMode, s.PermissionRules, x, p)
	return policy.decision, policy.decision != ""
}

// BackgroundConfiguredPermission applies the same fixed session/tool policy
// to a child process request before opening a task-owned human review.
func (s *Service) BackgroundConfiguredPermission(x harness.Session, p harness.PermissionRequest) (harness.PermissionDecision, bool) {
	return s.configuredPermission(x, p)
}

func (s *Store) SaveConfig(ctx context.Context, x harness.Session) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = saveSessionConfigTx(ctx, tx, x); err != nil {
		return err
	}
	return tx.Commit()
}

func saveSessionConfigTx(ctx context.Context, tx *sql.Tx, x harness.Session) error {
	result, err := tx.ExecContext(ctx, `UPDATE harness_sessions SET model=?,mode=?,updated_at=? WHERE id=?`, x.Model, x.Mode, timestamp(), x.ID)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return harness.ErrNotFound
	}
	selection, err := json.Marshal(x.SessionSelection)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO harness_session_configs(session_id,approval_mode,subagents,version,reasoning_effort,thinking_mode,max_run_tokens,max_run_model_calls,max_run_tool_calls,budget_version,role_config) VALUES(?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(session_id) DO UPDATE SET role_config=excluded.role_config, approval_mode=excluded.approval_mode,subagents=excluded.subagents,version=excluded.version,reasoning_effort=excluded.reasoning_effort,thinking_mode=excluded.thinking_mode,max_run_tokens=excluded.max_run_tokens,max_run_model_calls=excluded.max_run_model_calls,max_run_tool_calls=excluded.max_run_tool_calls,budget_version=excluded.budget_version`, x.ID, x.ApprovalMode, x.Subagents, x.ConfigVersion, x.ReasoningEffort, x.ThinkingMode, x.MaxRunTokens, x.MaxRunModelCalls, x.MaxRunToolCalls, x.BudgetVersion, string(selection))
	return err
}
