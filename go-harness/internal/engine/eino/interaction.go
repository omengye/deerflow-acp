package eino

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	durablebudget "github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
	"github.com/omengye/deerflow-acp/go-harness/internal/mcp"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
)

type PermissionIntent = interaction.PermissionIntent
type PermissionResume = interaction.PermissionResume
type InteractionBroker = interaction.InteractionBroker
type ExecutionInterruptBinding = interaction.ExecutionInterruptBinding
type StagedExecutionCheckpoint = interaction.StagedExecutionCheckpoint
type ExecutionHooks = interaction.ExecutionHooks

func WithExecutionHooks(ctx context.Context, hooks ExecutionHooks) context.Context {
	return interaction.WithExecutionHooks(ctx, hooks)
}
func executionHooks(ctx context.Context) *ExecutionHooks { return interaction.FromContext(ctx) }

// BindExecutionHooks preserves host authority when a native background runner
// supplies its own invocation contexts after PrepareAttempt has returned.
func BindExecutionHooks(agent adk.ResumableAgent, hooks ExecutionHooks) adk.ResumableAgent {
	return &executionHookAgent{ResumableAgent: agent, hooks: hooks}
}

// Native runners supply fresh Run/Resume contexts. Carry the validated budget
// scope and lease-bound task feed across, without inheriting the foreground
// feed or the preparation context's cancellation.
func BindExecutionAttempt(ctx context.Context, agent adk.ResumableAgent, hooks ExecutionHooks, scope durablebudget.Scope) adk.ResumableAgent {
	a := &executionHookAgent{ResumableAgent: agent, hooks: hooks, scope: scope}
	if feed, ok := interaction.TaskSteering(ctx); ok {
		a.taskSteering = &feed
	}
	return a
}

type executionHookAgent struct {
	adk.ResumableAgent
	hooks        ExecutionHooks
	scope        durablebudget.Scope
	taskSteering *interaction.SteeringFeed
}

func (a *executionHookAgent) context(ctx context.Context) context.Context {
	ctx = WithExecutionHooks(ctx, a.hooks)
	if a.scope.RootBudgetID != "" {
		ctx = durablebudget.WithScope(ctx, a.scope)
	}
	if a.taskSteering != nil {
		ctx = interaction.WithTaskSteering(ctx, *a.taskSteering)
	}
	return ctx
}

func (a *executionHookAgent) Run(ctx context.Context, input *adk.AgentInput, opts ...adk.AgentRunOption) *adk.AsyncIterator[*adk.AgentEvent] {
	return a.ResumableAgent.Run(a.context(ctx), input, opts...)
}
func (a *executionHookAgent) Resume(ctx context.Context, info *adk.ResumeInfo, opts ...adk.AgentRunOption) *adk.AsyncIterator[*adk.AgentEvent] {
	return a.ResumableAgent.Resume(a.context(ctx), info, opts...)
}

// PermissionInterruptBindings extracts only this adapter's registered native
// permission contexts, rejecting foreign/ambiguous root causes.
func PermissionInterruptBindings(contexts []*adk.InterruptCtx) ([]ExecutionInterruptBinding, error) {
	return collectInterruptBindings(contexts)
}

type permissionInterrupt struct {
	Intent PermissionIntent
	CallID string
}
type skillSourceDigestKey struct{}
type permissionState struct {
	PreparedSkill, SkillSourceDigest             string
	Intent                                       PermissionIntent
	RequestHash, RootBudgetID, BudgetOperationID string
}

func init() {
	schema.Register[*permissionInterrupt]()
	schema.Register[permissionState]()
	schema.Register[PermissionResume]()
	schema.Register[interaction.RoleCancellationResume]()
}

func permissionHash(req harness.PermissionRequest) string {
	// Keep the native checkpoint hash compatible with older approvals.
	// The durable broker separately checks any stored MCP origin.
	req.MCPServer, req.MCPTool = "", ""
	data, _ := json.Marshal(req)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}
func matchesPermissionCheckpoint(hash string, req harness.PermissionRequest) bool {
	if hash == permissionHash(req) {
		return true
	}
	// Old checkpoints predate the optional mobile enrollment metadata. Their
	// stored approval cannot offer a form and still binds the original arguments.
	if req.CredentialScope == nil {
		return false
	}
	req.CredentialScope = nil
	return hash == permissionHash(req)
}
func toolBudgetDigest(name, args string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(name+"\x00"+args)))
}

func (m *toolMiddleware) requestFor(ctx context.Context, tc *adk.ToolContext, arguments json.RawMessage) harness.PermissionRequest {
	var destination string
	var scope *harness.ServiceCredentialScope
	if !secrets.Disallowed(ctx) {
		scope, _ = m.credentialScopeForApproval(ctx, tc.Name, arguments)
	}
	if lookup := m.scopeLookup(ctx, tc.Name); lookup != nil && harness.HasCredentialMarker(arguments) {
		if scope != nil {
			destination = scope.Service
		} else {
			target, _ := lookup(string(arguments))
			destination = target.Service
		}
	}
	origin := m.mcpOrigin(ctx, tc.Name)
	request := harness.PermissionRequest{
		ID: m.sink.request.RunID + "/" + tc.CallID, SessionID: m.sink.request.Session.ID,
		RunID: m.sink.request.RunID, ConfigVersion: m.sink.request.Session.ConfigVersion,
		ToolCallID: tc.CallID, ToolName: tc.Name, Arguments: append(json.RawMessage(nil), arguments...),
		TrustedBuiltin: m.isTrusted(tc.Name) && origin.Server == "",
		MCPServer:      origin.Server, MCPTool: origin.Original,
		CredentialScope: scope, CredentialTarget: destination,
	}
	if origin.Server != "" && scope == nil && destination == "" {
		if m.sink.request.Session.EffectiveApproval(m.permissionMode) == harness.ApprovalAuto {
			request.MCPReviewInfo = origin.reviewInfo(ctx)
		}
	}
	return request
}

type injectedOriginsKey struct{}
type toolOrigin struct {
	mcp.CatalogTool
	adapter tool.BaseTool
}
type toolOrigins map[string]toolOrigin

func originOf(t tool.BaseTool, name string) (toolOrigin, bool) {
	provider, ok := t.(interface{ MCPOrigin() (string, string) })
	if !ok {
		return toolOrigin{}, false
	}
	server, original := provider.MCPOrigin()
	return toolOrigin{CatalogTool: mcp.CatalogTool{ToolPin: mcp.ToolPin{Server: server, Name: name}, Original: original}, adapter: t}, true
}

func (origins toolOrigins) bind(t tool.BaseTool, name string, trusted bool) {
	if !trusted {
		if origin, ok := originOf(t, name); ok {
			origins[name] = origin
		}
	}
}

// mcpOrigin finds the MCP server and original tool name behind an exposed
// MCP tool name: an eagerly bound tool reports it, a discovered one is in the
// lease's catalog. Built-in tools have no origin.
func (m *toolMiddleware) mcpOrigin(ctx context.Context, name string) toolOrigin {
	if batch, _ := ctx.Value(mcpBatchKey{}).(map[string]tool.BaseTool); batch[name] != nil {
		if origin, ok := originOf(batch[name], name); ok {
			return origin
		}
	}
	if injected, _ := ctx.Value(injectedOriginsKey{}).(toolOrigins); injected != nil {
		if origin, ok := injected[name]; ok {
			return origin
		}
	}
	if m.isTrusted(name) {
		return toolOrigin{}
	}
	if origin, ok := m.origins[name]; ok {
		return origin
	}
	if m.mcp == nil {
		return toolOrigin{}
	}
	for _, server := range m.mcp.Catalog() {
		for _, t := range server.Tools {
			if t.Name == name {
				return toolOrigin{CatalogTool: t}
			}
		}
	}
	return toolOrigin{}
}

// admitTool handles the one-time logical tool admission. A native permission
// resume transfers the already-counted paused reservation to the new attempt.
func (m *toolMiddleware) admitTool(ctx context.Context, tc *adk.ToolContext, args string, resume *permissionState) error {
	if m.budget.ledger == nil {
		if resume != nil {
			return nil
		}
		return m.budget.tool()
	}
	req := durablebudget.ToolRequest{OperationID: rand.Text(), Digest: toolBudgetDigest(tc.Name, args)}
	var grant durablebudget.Reservation
	var err error
	if resume != nil {
		grant, err = m.budget.ledger.ResumeTool(ctx, m.budget.scope, req, resume.BudgetOperationID)
	} else {
		grant, err = m.budget.ledger.ReserveTool(ctx, m.budget.scope, req)
	}
	if err != nil {
		return m.budget.classify(err)
	}
	m.grants.Store(tc, grant)
	return nil
}

func (m *toolMiddleware) interruptPermission(ctx context.Context, tc *adk.ToolContext, state permissionState) error {
	// A sibling may lose its lease before the graph emits its interrupt
	// event. This durable permission still needs the parent's checkpoint.
	if observation, ok := ctx.Value(roleTreeObservationKey{}).(*roleTreeObservation); ok {
		observation.permissionPending.Store(true)
	}
	if value, ok := m.grants.LoadAndDelete(tc); ok {
		grant := value.(durablebudget.Reservation)
		if err := m.budget.ledger.PauseTool(ctx, grant); err != nil {
			// Keep the grant available for the normal failure cleanup path.
			m.grants.Store(tc, grant)
			return err
		}
		state.BudgetOperationID = grant.OperationID
		batch, _ := ctx.Value(mcpBatchKey{}).(map[string]tool.BaseTool)
		if pin, ok := batch[tc.Name].(interface {
			RetainPausedOperation(string, func(context.Context, string) bool)
		}); ok {
			pin.RetainPausedOperation(grant.OperationID, m.budget.ledger.ToolStillPaused)
		}
	}
	// A suspended permission stays a pending durable receipt/card. It has no
	// terminal tool_end, and closeOpen must not manufacture one during join.
	m.sink.mu.Lock()
	delete(m.sink.active, tc.CallID)
	m.sink.mu.Unlock()
	return tool.StatefulInterrupt(ctx, &permissionInterrupt{Intent: state.Intent, CallID: tc.CallID}, state)
}

func (m *toolMiddleware) governedPermission(ctx context.Context, tc *adk.ToolContext, args string, req harness.PermissionRequest, hooks *ExecutionHooks) (harness.PermissionDecision, error) {
	was, has, saved := tool.GetInterruptState[permissionState](ctx)
	if was {
		if !has || saved.Intent.ID == "" || saved.Intent.Version < 1 || !matchesPermissionCheckpoint(saved.RequestHash, req) || saved.RootBudgetID != m.sink.request.RootBudgetID {
			return "", fmt.Errorf("%w: permission checkpoint identity changed", harness.ErrInvalidInput)
		}
		target, hasData, data := tool.GetResumeContext[any](ctx)
		if !target || !hasData {
			return "", m.interruptPermission(ctx, tc, saved)
		}
		resume, err := decodePermissionResume(data, hooks)
		if err != nil {
			return "", err
		}
		if resume.IntentID != saved.Intent.ID || resume.IntentVersion != saved.Intent.Version || resume.GrantID == "" {
			return "", fmt.Errorf("%w: permission resume identity changed", harness.ErrInvalidInput)
		}
		decision, err := hooks.Broker.ResolvePermission(ctx, req, saved.Intent, resume.GrantID)
		if err != nil {
			return "", err
		}
		if decision != harness.AllowOnce && decision != harness.AllowAlways && decision != harness.AllowSecretRefresh && decision != harness.RejectOnce && decision != harness.RejectAlways {
			return "", fmt.Errorf("%w: permission grant has no definitive decision", harness.ErrInvalidInput)
		}
		if err = m.admitTool(ctx, tc, args, &saved); err != nil {
			return "", err
		}
		return decision, nil
	}
	if err := m.admitTool(ctx, tc, args, nil); err != nil {
		return "", err
	}
	permissionCtx := ctx
	if work, ok := ctx.Value(roleWorkKey{}).(roleWork); ok && work.controller.Durable() {
		provenance := interaction.PermissionProvenance{RootID: work.rootID, RoleID: work.id}
		if value, ok := m.grants.Load(tc); ok {
			provenance.OperationID = value.(durablebudget.Reservation).OperationID
		}
		permissionCtx = interaction.WithPermissionProvenance(ctx, provenance)
	}
	intent, err := hooks.Broker.PreparePermission(permissionCtx, req)
	if err != nil {
		return "", err
	}
	if intent.ID == "" || intent.Version < 1 {
		return "", errors.New("permission broker returned an invalid intent")
	}
	if policy, ok := hooks.Broker.(interaction.PolicyPermissionBroker); ok {
		decision, handled, err := policy.ResolvePolicyPermission(ctx, req, intent)
		if err != nil {
			return "", err
		}
		if handled {
			if decision != harness.AllowOnce && decision != harness.AllowAlways && decision != harness.RejectOnce && decision != harness.RejectAlways {
				return "", fmt.Errorf("%w: policy permission has no definitive decision", harness.ErrInvalidInput)
			}
			return decision, nil
		}
	}
	state := permissionState{Intent: intent, RequestHash: permissionHash(req), RootBudgetID: m.sink.request.RootBudgetID}
	if digest, ok := ctx.Value(skillSourceDigestKey{}).(string); ok && tc.Name == "skill_run" {
		state.PreparedSkill, state.SkillSourceDigest = args, digest
	}
	return "", m.interruptPermission(ctx, tc, state)
}

// Native backgroundtask/subagent persists resume data as JSON and decodes it
// with UseNumber. Accept that exact representation only when it matches a
// host-owned grant; never coerce floats, arbitrary objects, or native targets.
func decodePermissionResume(data any, hooks *ExecutionHooks) (PermissionResume, error) {
	if resume, ok := data.(PermissionResume); ok {
		return resume, nil
	}
	invalid := fmt.Errorf("%w: invalid permission resume data", harness.ErrInvalidInput)
	object, ok := data.(map[string]any)
	if !ok || len(object) != 3 {
		return PermissionResume{}, invalid
	}
	intentID, intentOK := object["IntentID"].(string)
	grantID, grantOK := object["GrantID"].(string)
	version, versionOK := object["IntentVersion"].(json.Number)
	if !intentOK || intentID == "" || !grantOK || grantID == "" || !versionOK {
		return PermissionResume{}, invalid
	}
	intentVersion, err := version.Int64()
	if err != nil || intentVersion < 1 {
		return PermissionResume{}, invalid
	}
	resume := PermissionResume{IntentID: intentID, IntentVersion: intentVersion, GrantID: grantID}
	if hooks != nil {
		for _, trusted := range hooks.Targets {
			if trusted == resume {
				return resume, nil
			}
		}
	}
	return PermissionResume{}, fmt.Errorf("%w: permission resume data has no trusted grant", harness.ErrInvalidInput)
}

func isPermissionInterrupt(err error) bool { _, ok := compose.IsInterruptRerunError(err); return ok }

func collectInterruptBindings(contexts []*adk.InterruptCtx) ([]ExecutionInterruptBinding, error) {
	bindings := make(map[string]ExecutionInterruptBinding)
	intents := make(map[string]string)
	for _, item := range contexts {
		if item == nil {
			continue
		}
		info, ok := item.Info.(*permissionInterrupt)
		if !ok {
			if item.IsRootCause {
				return nil, errors.New("unsupported execution interrupt")
			}
			continue
		}
		if info == nil || info.Intent.ID == "" || info.Intent.Version < 1 || item.ID == "" {
			return nil, errors.New("invalid permission interrupt context")
		}
		binding := ExecutionInterruptBinding{IntentID: info.Intent.ID, IntentVersion: info.Intent.Version, NativeInterruptID: item.ID, RoleID: info.Intent.RoleID}
		if prior, ok := bindings[item.ID]; ok && prior != binding {
			return nil, errors.New("conflicting permission interrupt context")
		}
		if prior, ok := intents[info.Intent.ID]; ok && prior != item.ID {
			return nil, errors.New("one permission intent has multiple native targets")
		}
		bindings[item.ID] = binding
		intents[info.Intent.ID] = item.ID
	}
	if len(bindings) == 0 {
		return nil, errors.New("execution interrupt has no permission target")
	}
	result := make([]ExecutionInterruptBinding, 0, len(bindings))
	for _, binding := range bindings {
		result = append(result, binding)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].NativeInterruptID < result[j].NativeInterruptID })
	return result, nil
}

func resumeParams(hooks *ExecutionHooks, saved *checkpointEnvelope) (*adk.ResumeParams, error) {
	if saved == nil {
		return nil, nil
	}
	if len(saved.Interrupts) == 0 && len(saved.TaskWaits) == 0 {
		if hooks != nil && (len(hooks.Targets) > 0 || len(hooks.WaitTargets) > 0 || len(hooks.Cancellations) > 0) {
			return nil, errors.New("resume targets do not belong to a permission checkpoint")
		}
		return nil, nil
	}
	if hooks == nil || hooks.Broker == nil || hooks.StageCheckpoint == nil || len(hooks.Targets)+len(hooks.Cancellations) != len(saved.Interrupts) {
		return nil, errors.New("permission checkpoint requires all trusted resume targets")
	}
	params := &adk.ResumeParams{Targets: make(map[string]any, len(hooks.Targets))}
	for _, binding := range saved.Interrupts {
		if stop, ok := hooks.Cancellations[binding.NativeInterruptID]; ok {
			if _, collision := hooks.Targets[binding.NativeInterruptID]; collision || stop.RoleID == "" || stop.RoleID != binding.RoleID || stop.IntentID != binding.IntentID || stop.IntentVersion != binding.IntentVersion {
				return nil, errors.New("cancellation target does not match permission checkpoint")
			}
			params.Targets[binding.NativeInterruptID] = stop
			continue
		}
		resume, ok := hooks.Targets[binding.NativeInterruptID]
		if !ok || resume.IntentID != binding.IntentID || resume.IntentVersion != binding.IntentVersion || resume.GrantID == "" {
			return nil, errors.New("resume target does not match permission checkpoint")
		}
		params.Targets[binding.NativeInterruptID] = resume
	}
	if len(saved.TaskWaits) > 0 && (!saved.TaskWaitsEnabled || !hooks.TaskWaitsEnabled) {
		return nil, errors.New("task wait checkpoint requires host task wait support")
	}
	seen := make(map[string]bool, len(saved.TaskWaits))
	for _, binding := range saved.TaskWaits {
		if binding.NativeInterruptID == "" || seen[binding.NativeInterruptID] {
			return nil, errors.New("invalid or duplicate task wait target")
		}
		seen[binding.NativeInterruptID] = true
		if _, collision := params.Targets[binding.NativeInterruptID]; collision {
			return nil, errors.New("task wait target collides with permission target")
		}
		wait, ready := hooks.WaitTargets[binding.NativeInterruptID]
		if ready {
			if wait != binding.Wait {
				return nil, errors.New("resume target does not match task wait checkpoint")
			}
			params.Targets[binding.NativeInterruptID] = wait
		}
	}
	for id := range hooks.WaitTargets {
		if !seen[id] {
			return nil, errors.New("unexpected task wait resume target")
		}
	}
	// A mixed checkpoint may resume permissions first. Pure waits require
	// every dependency to be ready; an empty target set would resume broadly.
	if len(saved.Interrupts) == 0 && len(hooks.WaitTargets) != len(saved.TaskWaits) {
		return nil, errors.New("task wait checkpoint requires all trusted ready targets")
	}
	return params, nil
}

// Foreground native checkpoints may contain both permissions and descendant
// waits. Composite wrapper contexts are not independent recovery targets.
func collectExecutionInterrupts(contexts []*adk.InterruptCtx, allowWaits bool) ([]ExecutionInterruptBinding, []interaction.TaskWaitBinding, error) {
	var permissions []*adk.InterruptCtx
	waits := map[string]interaction.TaskWaitBinding{}
	calls := map[string]string{}
	for _, item := range contexts {
		if item == nil || !item.IsRootCause {
			continue
		}
		if info, ok := item.Info.(*interaction.TaskWaitInterrupt); ok && allowWaits {
			if info == nil || item.ID == "" || info.Wait.CallID == "" || info.Wait.TaskID == "" || info.Wait.AfterVersion < 1 {
				return nil, nil, errors.New("invalid task wait interrupt context")
			}
			binding := interaction.TaskWaitBinding{Wait: info.Wait, NativeInterruptID: item.ID}
			if previous, exists := waits[item.ID]; exists && previous != binding {
				return nil, nil, errors.New("conflicting task wait interrupt context")
			}
			if previous, exists := calls[info.Wait.CallID]; exists && previous != item.ID {
				return nil, nil, errors.New("one task wait call has multiple native targets")
			}
			waits[item.ID], calls[info.Wait.CallID] = binding, item.ID
		} else {
			permissions = append(permissions, item)
		}
	}
	var bindings []ExecutionInterruptBinding
	if len(permissions) > 0 || len(waits) == 0 {
		var err error
		bindings, err = collectInterruptBindings(permissions)
		if err != nil {
			return nil, nil, err
		}
	}
	for _, binding := range bindings {
		if _, collision := waits[binding.NativeInterruptID]; collision {
			return nil, nil, errors.New("permission and task wait share native target")
		}
	}
	result := make([]interaction.TaskWaitBinding, 0, len(waits))
	for _, wait := range waits {
		result = append(result, wait)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].NativeInterruptID < result[j].NativeInterruptID })
	return bindings, result, nil
}
