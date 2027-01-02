// Package guard gates ADK Runner.Run tool dispatch through DeerFlow's trusted
// host. Construct one Guard per attempt and install it last, after any argument
// rewriting. The host owns the run, grants and ledger attempt lifecycle.
package guard

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/provider"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
	"github.com/omengye/deerflow-acp/go-harness/internal/permissionreview"
	"github.com/omengye/deerflow-acp/go-harness/internal/progress"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
	hostsession "github.com/omengye/deerflow-acp/go-harness/internal/session"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/plugin"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/genai"
)

type ReceiptReader interface {
	ListToolReceipts(context.Context, string) ([]harness.ToolReceipt, error)
}

// Source describes the currently authorized MCP binding, using host-owned
// identifiers. Binding must change when endpoint or execution authority changes.
type Source struct {
	Server, Original, Binding, Generation, Definition string
	// Pinning an idle desktop endpoint may establish the first connection.
	// After approval, even an identical schema cannot replace that connection
	// in the same binding. RestoreOrigin is set only by a host recipe or a
	// coordinator which explicitly permits a new binding.
	Connection, RestoreOrigin string `json:",omitempty"`
}

type Config struct {
	ACP                                       *ACPJob
	Live                                      harness.PermissionHandler
	AppName, UserID, SessionID, RunID, RoleID string
	ConfigVersion                             int64
	// ForegroundRole binds new permission intents to a durable child and
	// to the operation whose admission must survive its interruption.
	ForegroundRole bool
	// NativeSessionID can identify a rebuilt ADK session generation. Durable
	// receipts and budgets always use the logical host SessionID.
	NativeSessionID string
	Sessions        session.Service
	Secrets         *secrets.Vault
	// Prepare binds host-owned metadata and normalizes arguments before the
	// identity, receipt, permission request and authorization are constructed.
	Prepare  func(context.Context, harness.PermissionRequest) (harness.PermissionRequest, error)
	Receipts ReceiptReader
	// Emit must synchronously persist tool_start, claim the pending receipt
	// and consume any grant atomically on tool_execute, and persist tool_end.
	Emit harness.EventHandler
	// Authorize must check host policy. Return tool.ErrConfirmationRequired
	// to pause. On resume resolve the host-issued grant without consuming it.
	Authorize harness.PermissionHandler
	// Source returns the current MCP identity, or the zero value for a local
	// tool. Missing or ambiguous MCP bindings must return an error.
	Source   func(agent.ReadonlyContext, string) (Source, error)
	Ledger   *budget.Ledger
	Scope    budget.Scope
	Metrics  *provider.Metrics
	Progress *progress.State
	PreModel func(*model.LLMRequest) error
	Estimate func(*model.LLMRequest) (input int64, output int, err error)
	// PauseModelSlot temporarily releases the role I/O model slot while
	// sleeping during retry backoff, returning a resume callback to re-acquire
	// it before dispatching the retry.
	PauseModelSlot func(context.Context) (func(context.Context) error, error)
}

type Guard struct {
	previousSummaries   map[string]bool
	promptInvocation    string
	cfg                 Config
	documents           harness.Session
	trace               func(context.Context, harness.PermissionRequest) *harness.PermissionTrace
	bindRefresh         func(context.Context, agent.Context) context.Context
	desktopGrantRemoved func(string) bool
	delegation          tool.Tool
	suspended           []Delegation
	deliveries          map[string]delegationResult
	plugin              *plugin.Plugin
	mu                  sync.Mutex
	err                 error
	waits               []interaction.TaskWaitBinding
	inlineBytes         int
	native              session.Session
	cursor              int64
	steeringKey         string
	active              sync.Map
	grants              sync.Map
	arguments           sync.Map // argumentKey -> argumentBytes, current batch only
	definitions         sync.Map
	modelMu             sync.Mutex
	progress            progress.State
	model               *budget.Reservation
	observation         provider.Observation
	request             budget.ModelRequest
	modelErr            error
	probe               bool
	localOverflow       bool
}

func New(c Config) (*Guard, error) {
	if c.NativeSessionID == "" {
		c.NativeSessionID = c.SessionID
	}
	if c.AppName == "" || c.UserID == "" || c.SessionID == "" || c.RunID == "" || c.Receipts == nil || c.Emit == nil || c.Authorize == nil {
		return nil, harness.ErrInvalidInput
	}
	if c.Ledger != nil && (c.Scope.SessionID != c.SessionID || c.Scope.MemberID != c.RunID || c.Estimate == nil) {
		return nil, budget.ErrScope
	}
	g := &Guard{cfg: c}
	if c.Metrics != nil {
		c.Metrics.WireArguments = g.captureArguments
		c.Metrics.SealSecrets = g.sealSecrets
		c.Metrics.SealedArguments = g.checkSealedArguments
	}
	if c.Progress != nil {
		g.progress = *c.Progress
	}
	if c.Metrics != nil && c.Ledger != nil {
		c.Metrics.Retry = g.retryModel
		c.Metrics.Failure = g.modelFailed
	}
	p, err := plugin.New(plugin.Config{
		Name: "deerflow-guard", OnUserMessageCallback: g.ingress,
		BeforeToolCallback: g.beforeTool, AfterToolCallback: g.afterTool,
		BeforeModelCallback: g.beforeModel, AfterModelCallback: g.afterModel,
		AfterRunCallback: g.finishModel,
	})
	if err != nil {
		return nil, err
	}
	g.plugin = p
	return g, nil
}

func (g *Guard) Plugin() *plugin.Plugin { return g.plugin }

// BindDocumentSession installs the host toolset's workspace and Team scope
// before starting the Runner. Local document access still requires the live
// dispatch context and cannot be restored from the approval payload.
func (g *Guard) BindDocumentSession(x harness.Session) { g.documents = x }

// BindPermissionTrace supplies the host's initial routing decision for the
// durable audit row. The permission broker can refine pending decisions.
func (g *Guard) BindPermissionTrace(fn func(context.Context, harness.PermissionRequest) *harness.PermissionTrace) {
	g.trace = fn
}

// BindDesktopRevocation installs the host lease check before Runner.Run.
func (g *Guard) BindDesktopRevocation(removed func(string) bool) { g.desktopGrantRemoved = removed }

// BindRefreshDispatch propagates the executing ADK tool context through host
// authorization wrappers so AllowSecretRefresh always binds strictly to the
// exact executing tool call.
func (g *Guard) BindRefreshDispatch(fn func(context.Context, agent.Context) context.Context) {
	g.bindRefresh = fn
}

// Err must be checked after draining the runner. ADK can surface a callback
// error as ordinary tool feedback, which must never become a successful run.
func (g *Guard) Err() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.err
}

func (g *Guard) fail(err error) error {
	if err != nil {
		g.mu.Lock()
		if g.err == nil {
			g.err = err
		}
		g.mu.Unlock()
	}
	return err
}

type call struct {
	commit   func(context.Context) error
	request  harness.PermissionRequest
	source   Source
	identity string
	input    string
	grant    budget.Reservation
	content  []harness.Content
	receipt  *harness.ToolReceipt
}

type activeCall struct {
	call
	claimed bool
	handoff bool
	paused  bool
}

// Claim returns the approved, normalized arguments exactly once, only to the
// function tool executing on the same ADK context as the committed receipt.
func (g *Guard) Claim(ctx agent.Context, name string) (harness.PermissionRequest, error) {
	if g != nil {
		if value, ok := g.active.Load(ctx); ok {
			c := value.(*activeCall)
			g.mu.Lock()
			defer g.mu.Unlock()
			if g.err == nil && !c.claimed && c.request.ToolName == name && c.request.ToolCallID == ctx.FunctionCallID() {
				c.claimed = true
				return c.request, nil
			}
		}
	}
	return harness.PermissionRequest{}, harness.ErrPermissionDenied
}

func (g *Guard) source(ctx agent.ReadonlyContext, name string) (Source, error) {
	if g.cfg.Source == nil {
		return Source{}, nil
	}
	src, err := g.cfg.Source(ctx, name)
	if err != nil {
		return Source{}, err
	}
	if src != (Source{}) && (src.Binding == "" || src.Server == "" || src.Original == "" || src.Definition == "") {
		return Source{}, harness.ErrResourcesWaiting
	}
	return src, nil
}

func (g *Guard) call(ctx agent.ReadonlyContext, id, name string, args map[string]any) (call, error) {
	c := g.cfg
	if c.AppName != ctx.AppName() || c.UserID != ctx.UserID() || c.NativeSessionID != ctx.SessionID() || id == "" || name == "" {
		return call{}, harness.ErrPermissionDenied
	}
	if args == nil {
		args = map[string]any{}
	}
	data, err := json.Marshal(args)
	if err != nil {
		return call{}, err
	}
	input := digest(data)
	var approvedSkill []byte
	if v, ok := g.arguments.Load(argumentKey{ctx.InvocationID(), ctx.AgentName(), id, name}); ok {
		saved := v.(argumentBytes)
		if saved.wire != "" {
			if !sameArguments([]byte(saved.wire), data, name) {
				return call{}, harness.ErrReceiptConflict
			}
			data = []byte(saved.wire)
		}
		approvedSkill = saved.approvedSkill
	}
	req := harness.PermissionRequest{SessionID: c.SessionID, RunID: c.RunID, ConfigVersion: c.ConfigVersion, ToolCallID: id, ToolName: name, Arguments: data}
	src, err := g.source(ctx, name)
	if err != nil {
		return call{request: req}, err
	}
	req.MCPServer, req.MCPTool = src.Server, src.Original
	if c.Prepare != nil {
		req, err = c.Prepare(ctx, req)
		if err != nil {
			if src == (Source{}) && req.TrustedBuiltin && req.ToolName == name && req.ToolCallID == id && req.SessionID == c.SessionID && req.RunID == c.RunID && ctx.Err() == nil {
				if rejected, ok := rejectedArguments(req, err); ok {
					return rejected, nil
				}
			}
			return call{}, err
		}
		if len(approvedSkill) != 0 && req.TrustedBuiltin && name == "skill_run" {
			if !sameSkillScope(approvedSkill, req.Arguments) {
				return call{}, harness.ErrReceiptConflict
			}
			req.Arguments = append(json.RawMessage(nil), approvedSkill...)
		}
		if src != (Source{}) && src.Connection == "" {
			pinned, err := g.source(ctx, name)
			if err != nil {
				return call{}, err
			}
			src.Connection = pinned.Connection
			if pinned != src {
				return call{}, harness.ErrResourcesWaiting
			}
		}
	}
	identity, err := g.callIdentity(ctx.AgentName(), ctx.InvocationID(), req)
	if err != nil {
		return call{}, err
	}
	return call{request: req, source: src, identity: identity, input: input}, nil
}

func (g *Guard) callIdentity(author, invocation string, req harness.PermissionRequest) (string, error) {
	c := g.cfg
	bound, err := json.Marshal([]any{c.AppName, c.UserID, c.NativeSessionID, c.RoleID, author, invocation, req})
	if err != nil {
		return "", err
	}
	return digest(bound), nil
}

func digest(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }

func (g *Guard) emit(ctx context.Context, c call, kind, status string) error {
	p := c.request
	e := harness.RunEvent{SessionID: p.SessionID, RunID: p.RunID, ToolName: p.ToolName, ToolCallID: p.ToolCallID, Kind: kind, Status: status}
	if kind == "tool_start" {
		e.Arguments = p.Arguments
		if c.receipt != nil {
			e.PermissionTrace = &harness.PermissionTrace{Session: g.documents, Route: "validation"}
		} else if g.trace != nil {
			e.PermissionTrace = g.trace(ctx, p)
			if e.PermissionTrace != nil && e.PermissionTrace.Route == "policy_deny" && e.PermissionTrace.RuleID == "" {
				e.Arguments = json.RawMessage(`{}`)
			}
		}
	} else if kind == "tool_end" {
		e.Content, e.Receipt = c.content, c.receipt
	}
	return g.cfg.Emit(ctx, e)
}

func (g *Guard) beforeTool(ctx agent.Context, item tool.Tool, args map[string]any) (map[string]any, error) {
	if err := g.Err(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, g.fail(err)
	}
	c, err := g.call(ctx, ctx.FunctionCallID(), item.Name(), args)
	if err != nil {
		if g.unavailable(ctx, item, c, err) {
			return g.rejectUnavailable(ctx, c)
		}
		return nil, g.fail(err)
	}
	definition, err := Definition(item)
	if err != nil || (c.source != (Source{}) && definition != c.source.Definition) {
		return nil, g.fail(harness.ErrResourcesWaiting)
	}
	confirmation := ctx.ToolConfirmation()
	if confirmation != nil && c.receipt != nil {
		return nil, g.fail(harness.ErrReceiptConflict)
	}
	var paused string
	if confirmation == nil {
		if offered, ok := g.definitions.Load(item.Name()); !ok || !offered.(offer).accepts(definition, c.source) {
			return nil, g.fail(harness.ErrResourcesWaiting)
		}
		if err := g.emit(ctx, c, "tool_start", "pending"); err != nil {
			return nil, g.fail(err)
		}
		if _, err := steeringFence(ctx); err != nil {
			if errors.Is(err, interaction.ErrSteered) {
				return g.stopForSteering(ctx, c, false)
			}
			return nil, g.fail(err)
		}
		if c.receipt != nil {
			if err := g.emit(ctx, c, "tool_end", "failed"); err != nil {
				return nil, g.fail(err)
			}
			if response := skillRejection(c, nil); response != nil {
				return response, nil
			}
			return map[string]any{"error": c.receipt.Error}, nil
		}
	} else {
		value, ok := g.grants.LoadAndDelete(c.identity)
		if !ok {
			return nil, g.fail(harness.ErrPermissionDenied)
		}
		saved := value.(pending)
		if saved.Definition != definition || !saved.matches(c.source) || saved.Approved != confirmation.Confirmed || saved.Input != "" && saved.Input != c.input {
			return nil, g.fail(harness.ErrResourcesWaiting)
		}
		paused = saved.Operation
	}
	permissionCtx := context.Context(ctx)
	if g.bindRefresh != nil {
		permissionCtx = g.bindRefresh(permissionCtx, ctx)
	}
	early := g.cfg.ForegroundRole && confirmation == nil
	if early {
		if g.cfg.RoleID == "" || g.cfg.Ledger == nil {
			return nil, g.fail(budget.ErrScope)
		}
		if err := g.reserveTool(ctx, &c, ""); err != nil {
			return nil, g.failBeforeDispatch(ctx, c, err)
		}
		permissionCtx = g.operationContext(ctx, c)
	}
	authFailure := func(err error) error {
		if early {
			err = errors.Join(err, g.settleTool(context.WithoutCancel(ctx), c))
		}
		return g.fail(err)
	}
	var review permissionreview.Verdict
	authorize := g.cfg.Authorize
	if confirmation == nil {
		// A resumed grant already has a decision. Pass its original ADK
		// context through unchanged for one-use credential refresh.
		authorize = g.authorize
		permissionCtx = permissionreview.WithFeedback(permissionCtx, &review)
	}
	decision, authErr := authorize(permissionCtx, c.request)
	if err := g.Err(); err != nil {
		return nil, authFailure(err)
	}
	ask := errors.Is(authErr, tool.ErrConfirmationRequired) && confirmation == nil
	if !ask && authErr != nil {
		return nil, authFailure(authErr)
	}
	allow := decision == harness.AllowOnce || decision == harness.AllowAlways
	deny := decision == harness.RejectOnce || decision == harness.RejectAlways
	if !ask && ((!allow && !deny) || (confirmation != nil && confirmation.Confirmed != allow)) {
		return nil, authFailure(harness.ErrPermissionDenied)
	}
	if !early {
		if err := g.reserveTool(ctx, &c, paused); err != nil {
			if confirmation == nil {
				return nil, g.failBeforeDispatch(ctx, c, err)
			}
			return nil, g.fail(err)
		}
	}
	if ask {
		return nil, g.pause(ctx, c, definition)
	}
	// Check live shell targets only once the host has authorized this call.
	// Even an approved command must not escape through a relative path.
	// The ingress check can validate an approval, but cannot perform this
	// final filesystem check on behalf of the dispatch callback.
	var documentErr error
	if allow {
		documentErr = hostsession.CheckShellDocuments(ctx, g.documents, c.request)
		if documentErr != nil && !errors.Is(documentErr, harness.ErrPermissionDenied) {
			return nil, g.fail(errors.Join(documentErr, g.settleTool(context.WithoutCancel(ctx), c)))
		}
	}
	if deny || documentErr != nil {
		c.receipt = &harness.ToolReceipt{State: harness.ReceiptNotExecuted, FailureCode: "permission", Error: harness.ErrPermissionDenied.Error()}
		c.content = []harness.Content{{Type: "text", Text: c.receipt.Error}}
		if err := errors.Join(g.settleTool(ctx, c), g.emit(ctx, c, "tool_end", "failed")); err != nil {
			return nil, g.fail(err)
		}
		if deny && review.Decision == permissionreview.Deny {
			// Report supplies a closed set of reason codes. No reviewer
			// payload, prompt or free-form provider text reaches the agent.
			return map[string]any{"error": c.receipt.Error + ". Independent review: " + review.Reason + ". Do not retry this action or bypass the restriction."}, nil
		}
		if documentErr != nil {
			// A successful callback response short-circuits ADK dispatch.
			// No tool_execute event can consume the pending grant.
			return map[string]any{"error": c.receipt.Error}, nil
		}
		return map[string]any{"error": "Tool permission denied; the request was rejected. Do not retry without new authorization."}, nil
	}
	// A durable handoff does no external I/O. Its children own all actual
	// dispatches. Keep the counted parent reservation eligible for PauseTool.
	handoff := g.delegation != nil && item == g.delegation && c.request.TrustedBuiltin && c.source == (Source{})
	if !handoff {
		if err := g.dispatch(ctx, c.grant); err != nil {
			return nil, g.fail(errors.Join(err, g.settleTool(context.WithoutCancel(ctx), c)))
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, g.fail(errors.Join(err, g.settleTool(context.WithoutCancel(ctx), c)))
	}
	fenced, err := steeringFence(ctx)
	if err == nil {
		err = g.emit(fenced, c, "tool_execute", "in_progress")
	}
	if errors.Is(err, interaction.ErrSteered) {
		return g.stopForSteering(ctx, c, true)
	}
	if err != nil {
		return nil, g.fail(errors.Join(err, g.settleTool(context.WithoutCancel(ctx), c)))
	}
	g.active.Store(ctx, &activeCall{call: c, handoff: handoff})
	return nil, nil
}

func (g *Guard) afterTool(ctx agent.Context, _ tool.Tool, _, _ map[string]any, callErr error) (map[string]any, error) {
	raw, ok := g.active.LoadAndDelete(ctx)
	if !ok {
		return nil, nil
	}
	g.mu.Lock()
	c := raw.(*activeCall).call
	paused := raw.(*activeCall).paused
	claimed := raw.(*activeCall).claimed
	g.mu.Unlock()
	if paused {
		return nil, g.fail(callErr)
	}
	cleanup := context.WithoutCancel(ctx)
	settleErr := g.settleTool(cleanup, c)
	var controlErr error
	status := "completed"
	if callErr != nil {
		status = "failed"
		c.receipt, controlErr = failedReceipt(ctx, callErr, settleErr)
		c.content = append(c.content, harness.Content{Type: "text", Text: c.receipt.Error})
	} else if c.request.TrustedBuiltin && c.source == (Source{}) {
		switch c.request.ToolName {
		case "read_file":
			if v := permissionreview.ReadVersion(c.content); v != "" {
				c.receipt = &harness.ToolReceipt{ReadVersion: v}
			}
		case "write_file", "edit_file", "str_replace":
			var edit struct {
				Written bool
				Version string
			}
			if len(c.content) == 1 && json.Unmarshal([]byte(c.content[0].Text), &edit) == nil && edit.Written && len(edit.Version) == sha256.Size*2 {
				c.receipt = &harness.ToolReceipt{EditVersion: edit.Version}
			}
		}
	}
	err := errors.Join(settleErr, controlErr, g.emit(cleanup, c, "tool_end", status))
	if err == nil && callErr == nil && c.commit != nil {
		err = c.commit(cleanup)
	}
	if err == nil && callErr != nil && claimed {
		if response := skillRejection(c, callErr); response != nil {
			return response, nil
		}
		if response := g.openCLIFailure(c); response != nil {
			return response, nil
		}
		if len(c.content) <= 1 {
			if response := g.localFailure(c); response != nil {
				return response, nil
			}
		}
		if response := g.toolFailureResponse(c); response != nil {
			return response, nil
		}
		return nil, nil
	}
	return nil, g.fail(err)
}

// RecordResult keeps full, masked host evidence separate from the bounded
// representation ADK will place in model history. The terminal event publishes
// staged media together with the original tool receipt.
func (g *Guard) RecordResult(ctx agent.Context, content []harness.Content) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	value, ok := g.active.Load(ctx)
	if !ok || !value.(*activeCall).claimed {
		return harness.ErrPermissionDenied
	}
	value.(*activeCall).content = content
	return nil
}

// ReserveInline tracks parallel tool previews between successive model calls.
func (g *Guard) ReserveInline(n int) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if n > 2<<10 && n > 16<<10-g.inlineBytes {
		return false
	}
	g.inlineBytes += n
	return true
}

// Definition hashes the exact declaration exposed by the underlying tool.
func Definition(item tool.Tool) (string, error) {
	d, ok := item.(interface {
		Declaration() *genai.FunctionDeclaration
	})
	if !ok {
		return "", harness.ErrResourcesWaiting
	}
	decl := d.Declaration()
	if decl == nil || decl.Name != item.Name() {
		return "", harness.ErrResourcesWaiting
	}
	data, err := json.Marshal(decl)
	if err != nil {
		return "", err
	}
	return digest(data), nil
}
