package hosttools

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/hosttool"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
	"github.com/omengye/deerflow-acp/go-harness/internal/permissionreview"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
	"google.golang.org/adk/v2/agent"
)

func childTool(name string, owned bool) bool {
	switch name {
	case "ask_user_question", "task_note", "history_search", "history_read", "save_session_image", "skill_edit", "skill_inspect", "remember_memory", "forget_memory", "get_memory_state", "schedule_read", "schedule_manage", "secret_read", "secret_manage":
		return false
	case "background_agent", "task_status", "task_wait", "task_cancel", "task_send", "read_skill_file", "view_image":
		return owned
	}
	return true
}

func (s *Set) allows(name string, builtin bool, server, original string) bool {
	role := s.cfg.Policy
	if p := s.cfg.Request.RoleTools; p != nil {
		role = *p
	}
	return interaction.AllowSessionTool(s.cfg.Request.Session, s.cfg.Policy, role, name, builtin, server, original)
}

func (s *Set) readOnly() bool {
	x := s.cfg.Request.Session
	return x.Mode == "plan" || x.IsReadOnly()
}

// Prepare runs both at initial dispatch and when the runner reconstructs a
// confirmation. Only host-owned constructors can attach built-in provenance.
func (s *Set) Prepare(ctx context.Context, p harness.PermissionRequest) (harness.PermissionRequest, error) {
	x := s.cfg.Request.Session
	if p.SessionID != x.ID || p.ConfigVersion != x.ConfigVersion || p.RunID != s.cfg.Request.RunID || p.ToolCallID == "" {
		return p, harness.ErrPermissionDenied
	}
	e, err := s.lookup(p.ToolName)
	if err != nil {
		return p, err
	}
	if p.MCPServer != e.source.Server || p.MCPTool != e.source.Original || !s.allows(p.ToolName, e.trusted, p.MCPServer, p.MCPTool) {
		return p, harness.ErrPermissionDenied
	}
	if e.card.Name != "" {
		if err := s.remote.pin(ctx, e); err != nil {
			return p, err
		}
	}
	p.ID = p.RunID + "/" + p.ToolCallID
	p.TrustedBuiltin = e.trusted
	if s.cfg.ForegroundRole {
		p.OnceOnly, p.RequiresHuman = true, true
	}
	if s.cfg.Delegated && p.ToolName == "skill_run" {
		req := s.cfg.Request
		var target struct{ Name string }
		if !p.TrustedBuiltin || s.readOnly() || req.RoleTools == nil || !req.RoleTools.Allows("execute") ||
			json.Unmarshal(p.Arguments, &target) != nil || !slices.Contains(req.RoleSkills, target.Name) {
			return p, harness.MarkToolNotExecuted(harness.ErrPermissionDenied)
		}
	}
	if allowed, err := s.roleSkillAllowed(p); err != nil || !allowed {
		if err != nil || !x.TeamControlled() {
			return p, harness.ErrPermissionDenied
		}
		// The team member needs feedback for this call. Keep its identity
		// for a denied receipt, without preparing or touching the resource.
		return p, nil
	}
	if prepare, ok := e.base.(harness.ToolArgumentPreparer); ok {
		if p.ToolName == "execute" && e.trusted {
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(p.Arguments, &fields); err != nil {
				return p, err
			}
			if d := fields["description"]; len(d) > 0 && d[0] == '"' {
				delete(fields, "description")
				p.Arguments, err = json.Marshal(fields)
				if err != nil {
					return p, err
				}
			}
		}
		raw, err := prepare.PrepareToolArguments(interaction.WithToolCallID(ctx, p.ToolCallID), string(p.Arguments))
		if err != nil {
			return p, harness.MarkToolNotExecuted(err)
		}
		if !json.Valid([]byte(raw)) {
			return p, harness.ErrInvalidInput
		}
		p.Arguments = json.RawMessage(raw)
	}
	if err := s.credentials(ctx, e, &p); err != nil {
		return p, err
	}
	if err := s.validateSecretPlaceholders(ctx, p); err != nil {
		return p, harness.MarkToolNotExecuted(err)
	}
	if !e.trusted && p.MCPServer != "" && p.MCPTool != "" && p.CredentialScope == nil &&
		x.EffectiveApproval(s.cfg.PermissionMode) == harness.ApprovalAuto {
		p.MCPReviewInfo = mcpReviewInfo(ctx, e, p.ToolName)
	}
	return p, nil
}

// Use the exact adapter/card pinned for this call. Never discover a service for
// review or forward arbitrary Extra values, schema defaults or examples.
func mcpReviewInfo(ctx context.Context, e *entry, expectedName string) json.RawMessage {
	if e == nil || e.trusted {
		return nil
	}
	var spec *hosttool.Spec
	var err error
	if e.base != nil {
		spec, err = e.base.Info(ctx)
	} else if e.card.HasDefinition() {
		spec, err = e.card.Definition()
	}
	if err != nil || spec == nil || spec.Name != expectedName {
		return nil
	}
	type parameter struct {
		Type        string `json:"type,omitempty"`
		Description string `json:"description,omitempty"`
	}
	var meta struct {
		Description string               `json:"description,omitempty"`
		Parameters  map[string]parameter `json:"parameters,omitempty"`
		Required    []string             `json:"required,omitempty"`
		Hints       map[string]bool      `json:"annotations,omitempty"`
	}
	meta.Description = spec.Description
	if s := spec.InputSchema; s != nil && len(s.Properties) > 0 {
		meta.Parameters = make(map[string]parameter, len(s.Properties))
		meta.Required = s.Required
		for k, v := range s.Properties {
			if v != nil {
				meta.Parameters[k] = parameter{Type: v.Type, Description: v.Description}
			}
		}
	}
	if hints, ok := spec.Metadata["mcp.annotations"].(map[string]any); ok {
		meta.Hints = make(map[string]bool)
		for _, name := range []string{"readOnlyHint", "destructiveHint", "idempotentHint", "openWorldHint"} {
			if v, ok := hints[name].(bool); ok {
				meta.Hints[name] = v
			}
		}
		if len(meta.Hints) == 0 {
			meta.Hints = nil
		}
	}
	raw, err := json.Marshal(meta)
	if err != nil || len(raw) > 4096 || len(raw) <= 2 || permissionreview.Sensitive(raw) {
		return nil
	}
	return raw
}

// Authorize forwards protected calls to the existing broker. Neither a tool's
// display name nor an ADK confirmation can authorize a protected invocation.
func (s *Set) Authorize(ctx context.Context, p harness.PermissionRequest) (harness.PermissionDecision, error) {
	e, err := s.lookup(p.ToolName)
	if err != nil {
		return "", err
	}
	c := s.cfg
	x := c.Request.Session
	if p.ID != c.Request.RunID+"/"+p.ToolCallID || p.SessionID != x.ID || p.RunID != c.Request.RunID || p.ConfigVersion != x.ConfigVersion || p.TrustedBuiltin != e.trusted || p.MCPServer != e.source.Server || p.MCPTool != e.source.Original || !s.allows(p.ToolName, e.trusted, p.MCPServer, p.MCPTool) {
		return "", harness.ErrPermissionDenied
	}
	if allowed, err := s.roleSkillAllowed(p); err != nil {
		return "", err
	} else if !allowed {
		return harness.RejectOnce, nil
	}
	if e.trusted && p.ToolName == "ask_user_question" && !s.cfg.Delegated {
		return harness.AllowOnce, nil
	}
	route := s.permissionRoute(ctx, e, &p)
	switch route.Route {
	case "policy_deny":
		return harness.RejectOnce, nil
	case "pending":
	default:
		return harness.AllowOnce, nil
	}
	if c.Permission == nil {
		return "", harness.ErrPermissionDenied
	}
	if e.trusted && p.ToolName == "skill_run" && !p.RequiresHuman && x.EffectiveApproval(c.PermissionMode) == harness.ApprovalAuto {
		ctx = s.withSkillReviewSource(ctx, p)
	}
	offered := p
	offered.Arguments = slices.Clone(p.Arguments)
	decision, err := c.Permission(ctx, offered)
	if err != nil {
		return "", err
	}
	if decision == harness.PermissionCancelled {
		return "", context.Canceled
	}
	if decision == harness.AllowSecretRefresh {
		return s.authorizeRefresh(ctx, p)
	}
	return decision, nil
}

func (s *Set) trace(ctx context.Context, p harness.PermissionRequest) *harness.PermissionTrace {
	e, err := s.lookup(p.ToolName)
	if err != nil {
		return nil
	}
	return s.permissionRoute(ctx, e, &p)
}

func (s *Set) permissionRoute(ctx context.Context, e *entry, req *harness.PermissionRequest) *harness.PermissionTrace {
	c := s.cfg
	x := c.Request.Session
	p := *req
	trace := &harness.PermissionTrace{Session: x, Route: "pending"}
	protected := c.PermissionMode.RequiresToolPermission(p.ToolName, e.trusted)
	interactive := x.UsesSessionApproval()
	ask := protected || interactive || s.readOnly() || x.TeamControlled()
	if e.durableWait(p.ToolName) && !s.readOnly() && !x.TeamControlled() {
		// Waiting reads an existing authorized dependency. Explicit rules
		// below still apply, including an operator-specified prompt.
		ask = false
	}
	if interactive && !s.readOnly() && !x.TeamControlled() && e.trusted && !protected {
		switch x.ApprovalMode {
		case harness.ApprovalFullAccess:
			ask = false
		case harness.ApprovalAuto:
			ask = harness.ToolRisk(p, x.CWD, "") != harness.RiskLow
		}
	}
	explicit := harness.ExplicitSecretApproval(p) || p.CredentialScope != nil && secrets.RemoteEnrollmentHandler(ctx) != nil || p.ToolName == "skill_edit"
	if len(c.PermissionRules) > 0 {
		action, rule, _ := c.PermissionRules.Evaluate(p, x.CWD)
		if rule != nil {
			trace.RuleID = rule.ID
		}
		switch action {
		case harness.PermissionActionDeny:
			trace.Route = "policy_deny"
			return trace
		case harness.PermissionActionAsk:
			ask = true
			req.OnceOnly = true
		case harness.PermissionActionAllow:
			if sensitive, _ := harness.IsSensitiveWorkspace(x.CWD); sensitive {
				ask = true
				req.OnceOnly = true
			} else if !interactive && !s.readOnly() && !x.TeamControlled() {
				ask = false
			}
		}
	}
	if !ask && !explicit && !p.RequiresHuman {
		trace.Route = "builtin_safe"
		if x.ApprovalMode == harness.ApprovalFullAccess {
			trace.Route = "full_access"
		} else if trace.RuleID != "" {
			trace.Route = "policy_allow"
		}
	}

	return trace
}

type refreshGrant struct {
	id, name  string
	arguments [sha256.Size]byte
}

func refreshIdentity(p harness.PermissionRequest) refreshGrant {
	return refreshGrant{p.ID, p.ToolName, sha256.Sum256(p.Arguments)}
}

func (s *Set) refreshBindings(ctx context.Context, p harness.PermissionRequest) map[string]string {
	x := s.cfg.Request.Session
	if s.cfg.Delegated || secrets.Disallowed(ctx) || s.readOnly() || x.TeamControlled() ||
		(x.ApprovalMode != harness.ApprovalAsk && x.ApprovalMode != harness.ApprovalAuto) {
		return nil
	}
	return secrets.RefreshBindings(p)
}

type refreshDispatchKey struct{}

type refreshDispatch struct {
	ctx agent.Context
}

// WithRefreshDispatchContext carries the exact ADK tool agent.Context through
// host wrappers (such as permission review feedback or metered review hooks)
// so AllowSecretRefresh always binds its one-use write-back filter to the
// executing tool call and fails closed if that context is missing.
func WithRefreshDispatchContext(ctx context.Context, callCtx agent.Context) context.Context {
	return context.WithValue(ctx, refreshDispatchKey{}, refreshDispatch{ctx: callCtx})
}

func (s *Set) authorizeRefresh(ctx context.Context, p harness.PermissionRequest) (harness.PermissionDecision, error) {
	if s.refreshBindings(ctx, p) == nil {
		return "", harness.ErrPermissionDenied
	}
	// If the caller explicitly marked a dispatch authorization, bind strictly
	// to the supplied ADK tool context and fail closed if it is missing or
	// does not match this tool call.
	if raw := ctx.Value(refreshDispatchKey{}); raw != nil {
		d, ok := raw.(refreshDispatch)
		if !ok || d.ctx == nil || d.ctx.FunctionCallID() == "" || d.ctx.FunctionCallID() != p.ToolCallID {
			return "", harness.ErrPermissionDenied
		}
		if _, exists := s.refresh.LoadOrStore(d.ctx, refreshIdentity(p)); exists {
			return "", harness.ErrPermissionDenied
		}
		return harness.AllowOnce, nil
	}
	// Direct agent.Context callers (such as unit tests or unwrapped paths)
	// still bind to their exact tool context.
	if tc, ok := ctx.(agent.Context); ok && tc.FunctionCallID() != "" {
		if tc.FunctionCallID() != p.ToolCallID {
			return "", harness.ErrPermissionDenied
		}
		if _, exists := s.refresh.LoadOrStore(tc, refreshIdentity(p)); exists {
			return "", harness.ErrPermissionDenied
		}
	}
	// The broker keeps the original grant and consumes it at tool_execute.
	// ADK receives approval for one dispatch, never a reusable permission.
	return harness.AllowOnce, nil
}

func (s *Set) refreshContext(ctx agent.Context, p harness.PermissionRequest) (context.Context, error) {
	grant, ok := s.refresh.LoadAndDelete(ctx)
	if !ok {
		return ctx, nil
	}
	bindings := s.refreshBindings(ctx, p)
	if grant != refreshIdentity(p) || bindings == nil {
		return nil, harness.ErrPermissionDenied
	}
	return secrets.RestrictWriteBack(ctx, bindings), nil
}

func (s *Set) credentials(ctx context.Context, e *entry, p *harness.PermissionRequest) error {
	if s.cfg.Secrets == nil || s.cfg.Delegated || s.readOnly() || s.cfg.Request.Session.TeamControlled() || secrets.Disallowed(ctx) {
		return nil
	}
	var scope secrets.CredentialScope
	var err error
	if !e.trusted {
		if !harness.HasCredentialMarker(p.Arguments) {
			return nil
		}
		provider, ok := e.base.(interface {
			CredentialScope(string) (secrets.CredentialScope, error)
		})
		if !ok {
			return harness.ErrPermissionDenied
		}
		scope, err = provider.CredentialScope(string(p.Arguments))
		p.CredentialTarget = scope.Service
	} else {
		switch p.ToolName {
		case "execute", "bash":
			var in struct {
				Credential *secrets.CredentialBinding
				Secrets    map[string]string
			}
			if err := json.Unmarshal(p.Arguments, &in); err != nil {
				return err
			}
			if in.Credential == nil {
				return nil
			}
			scope, _, err = in.Credential.Bind("tool:"+p.ToolName, in.Secrets)
		case "web_fetch":
			var in struct{ URL, Credential, Account string }
			if err := json.Unmarshal(p.Arguments, &in); err != nil {
				return err
			}
			if in.Credential == "" {
				return nil
			}
			if in.Credential != "basic" && in.Credential != "bearer" {
				return harness.ErrInvalidInput
			}
			target, err := secrets.ServiceOrigin(in.URL)
			if err != nil {
				return err
			}
			scope, err = secrets.NewCredentialScope("tool:web_fetch", target, in.Account)
			if err != nil {
				return err
			}
		case "skill_run":
			var in struct {
				Plan struct {
					Credential *secrets.CredentialScope `json:"credential_scope"`
				} `json:"secret_plan"`
			}
			if err := json.Unmarshal(p.Arguments, &in); err != nil {
				return err
			}
			if in.Plan.Credential == nil {
				return nil
			}
			scope = *in.Plan.Credential
		default:
			return nil
		}
	}
	if err != nil {
		return err
	}
	p.CredentialScope = (*harness.ServiceCredentialScope)(&scope)
	_, err = secrets.ApprovalFields(*p)
	return err
}

func mayHaveSecretPlaceholder(args string) bool {
	return strings.Contains(args, "{{secret:") || strings.Contains(args, "\\u") || strings.Contains(args, "\\U")
}

func (s *Set) validateSecretPlaceholders(ctx context.Context, p harness.PermissionRequest) error {
	if s.cfg.Secrets == nil || secrets.Disallowed(ctx) {
		return nil
	}
	args := string(p.Arguments)
	if !mayHaveSecretPlaceholder(args) {
		return nil
	}
	switch p.ToolName {
	case "execute", "bash", "skill_run", "host_opencli":
		names, err := secrets.PlaceholderNames(args)
		if err != nil {
			return err
		}
		if len(names) > 0 {
			return errors.New("secret placeholders cannot be used in command lines")
		}
		return nil
	case "task", "skill", "write_todos", "invoke_acp_agent", "present_files":
		return nil
	}
	if p.TrustedBuiltin && p.ToolName != "web_fetch" {
		return nil
	}
	_, err := secrets.PlaceholderNames(args)
	return err
}

func (s *Set) dispatchArguments(ctx context.Context, p harness.PermissionRequest) (string, error) {
	args := string(p.Arguments)
	if s.cfg.Secrets == nil || secrets.Disallowed(ctx) || !mayHaveSecretPlaceholder(args) {
		return args, nil
	}
	switch p.ToolName {
	case "execute", "bash", "skill_run", "host_opencli":
		names, err := secrets.PlaceholderNames(args)
		if err != nil {
			return "", err
		}
		if len(names) > 0 {
			return "", errors.New("secret placeholders cannot be used in command lines")
		}
		return args, nil
	case "task", "skill", "write_todos", "invoke_acp_agent", "present_files":
		return args, nil
	}
	if p.TrustedBuiltin && p.ToolName != "web_fetch" {
		return args, nil
	}
	names, err := secrets.PlaceholderNames(args)
	if err != nil {
		return "", err
	}
	if len(names) == 0 {
		return args, nil
	}
	values, err := s.cfg.Secrets.Resolve(ctx, names)
	if err != nil {
		return "", err
	}
	defer func() {
		for _, v := range values {
			clear(v.Value)
		}
	}()
	out, err := secrets.SubstitutePlaceholders(args, values)
	if err != nil {
		return "", err
	}
	if p.CredentialScope != nil {
		e, err := s.lookup(p.ToolName)
		if err != nil {
			return "", err
		}
		q := p
		q.Arguments = json.RawMessage(out)
		q.CredentialScope = nil
		if err = s.credentials(ctx, e, &q); err != nil || q.CredentialScope == nil || *q.CredentialScope != *p.CredentialScope {
			return "", harness.ErrPermissionDenied
		}
	}
	return out, nil
}
