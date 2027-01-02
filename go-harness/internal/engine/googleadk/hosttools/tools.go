// Package hosttools adapts a single attempt's existing host tools and MCP lease
// to ADK. The extension factory owns their resources and cleanup.
package hosttools

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"sync"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/guard"
	"github.com/omengye/deerflow-acp/go-harness/internal/hosttool"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
	"github.com/omengye/deerflow-acp/go-harness/internal/mcp"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
	"github.com/omengye/deerflow-acp/go-harness/internal/skills"
	"github.com/omengye/deerflow-acp/go-harness/internal/toolidentity"
	"github.com/omengye/deerflow-acp/go-harness/internal/tools"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
)

type Config struct {
	Request                harness.RunRequest
	Tools                  []hosttool.Tool
	MCP                    *mcp.Lease
	MCPExposure, MCPOrigin string
	MCPHostRestore         bool
	Policy                 harness.ToolPolicy
	PermissionMode         harness.PermissionMode
	PermissionRules        harness.PermissionRuleSet
	Permission             harness.PermissionHandler
	Secrets                *secrets.Vault
	ToolImageImporter      harness.ToolImageImporter
	ToolOutputStore        harness.ToolOutputStore
	// Delegated attempts must get fresh background capabilities from the role
	// factory. Never pass the parent's task-management closures to a child.
	Delegated bool
	// ForegroundRole never inherits a remembered grant or a credential
	// from the root session. Each requested effect requires a new decision.
	ForegroundRole bool
	RoleTools      []hosttool.Tool
}

type Set struct {
	Tools    []tool.Tool
	Toolsets []tool.Toolset
	cfg      Config
	guard    *guard.Guard
	local    map[string]*entry
	remote   *directory
	refresh  sync.Map // agent.Context -> refreshGrant, only for the actual dispatch
}

type entry struct {
	item             tool.Tool
	trusted          bool
	base             hosttool.Tool
	card             mcp.CatalogTool
	source           guard.Source
	mu               sync.Mutex
	pinnedConnection string
}

func New(ctx context.Context, c Config) (*Set, error) {
	if err := c.Policy.Validate(); err != nil {
		return nil, err
	}
	if c.Request.RoleTools != nil {
		if err := c.Request.RoleTools.Validate(); err != nil {
			return nil, err
		}
	}
	if err := c.PermissionRules.Validate(); err != nil {
		return nil, err
	}
	if err := c.PermissionMode.Validate(); err != nil {
		return nil, err
	}
	s := &Set{cfg: c, local: make(map[string]*entry)}
	for _, group := range []struct {
		tools []hosttool.Tool
		owned bool
	}{{c.Tools, false}, {c.RoleTools, true}} {
		for _, t := range group.tools {
			if t == nil {
				return nil, harness.ErrInvalidInput
			}
			info, err := t.Info(ctx)
			if err != nil {
				return nil, err
			}
			if info == nil || info.Name == "" {
				return nil, harness.ErrInvalidInput
			}
			name := info.Name
			trusted := toolidentity.IsBuiltin(t, name)
			if c.Delegated && !childTool(name, group.owned) {
				continue
			}
			if name == "read_skill_file" && trusted && s.allows("skill", true, "", "") {
				if src, ok := t.(interface{ SkillSnapshot() *skills.Snapshot }); ok {
					if err := s.addSkills(ctx, src.SkillSnapshot()); err != nil {
						return nil, err
					}
				}
			}
			var server, original string
			if origin, ok := t.(originProvider); ok {
				server, original = origin.MCPOrigin()
				if server == "" || original == "" || c.MCPOrigin == "" || trusted {
					return nil, harness.ErrResourcesWaiting
				}
			}
			if !s.allows(name, trusted, server, original) {
				continue
			}
			if s.local[name] != nil || name == "mcp_discover" || name == "tool_search" || name == "skill" || name == "load_skill" || name == "load_skill_resource" || name == "list_skills" {
				return nil, fmt.Errorf("%w: duplicate or reserved tool %q", harness.ErrInvalidInput, name)
			}
			switch t.(type) {
			case hosttool.TextTool, hosttool.ContentTool:
			default:
				return nil, fmt.Errorf("%w: unsupported tool %q", harness.ErrInvalidInput, name)
			}
			e := &entry{base: t, trusted: trusted}
			if err := s.adapt(e, info); err != nil {
				return nil, err
			}
			if server != "" {
				def, err := guard.Definition(e.item)
				if err != nil {
					return nil, err
				}
				e.source = guard.Source{Server: server, Original: original, Binding: c.MCPOrigin, Generation: c.MCPOrigin, Definition: def}
			}
			s.local[name] = e
			s.Tools = append(s.Tools, e.item)
		}
	}
	if c.ToolOutputStore != nil && s.local["read_tool_output"] == nil && s.allows("read_tool_output", true, "", "") {
		reader, err := tools.ReadToolOutputTool(c.ToolOutputStore, c.Request.Session)
		if err != nil {
			return nil, err
		}
		info, err := reader.Info(ctx)
		if err != nil {
			return nil, err
		}
		e := &entry{trusted: true, base: reader}
		if err = s.adapt(e, info); err != nil {
			return nil, err
		}
		s.local[info.Name] = e
		s.Tools = append(s.Tools, e.item)
	}
	if c.MCP != nil {
		if err := c.MCP.Check(); err != nil {
			return nil, err
		}
		s.remote = &directory{set: s, entries: map[string]*entry{}}
		s.Toolsets = append(s.Toolsets, s.remote)
	}
	return s, nil
}

// Bind must run before the Runner starts. A raw FunctionTool.Run, including a
// direct invocation carrying a forged ADK ToolConfirmation, has no claim.
func (s *Set) Bind(g *guard.Guard) {
	g.BindDocumentSession(s.cfg.Request.Session)
	g.BindPermissionTrace(s.trace)
	g.BindRefreshDispatch(WithRefreshDispatchContext)
	if e := s.local["task"]; e != nil && e.trusted && e.base == nil && e.item.IsLongRunning() {
		g.BindDelegation(e.item)
	}
	if s.remote != nil {
		g.BindDesktopRevocation(func(server string) bool {
			return s.cfg.MCP.DesktopGrantRemoved(s.cfg.MCPOrigin, server)
		})
	}
	s.guard = g
}

func (s *Set) adapt(e *entry, info *hosttool.Spec) error {
	params := info.InputSchema
	if params == nil {
		params = &jsonschema.Schema{Type: "object"}
	}
	var err error
	name := info.Name
	// Background commands take their lifetime from the task. Older
	// callers still send a valid foreground timeout, which the command
	// backend validates and ignores. Keep all other schema checks intact.
	if e.trusted && s.cfg.Delegated && (name == "execute" || name == "bash") {
		key := "timeout_seconds"
		if name == "bash" {
			key = "timeout"
		}
		if params.Properties[key] == nil {
			clone := *params
			clone.Properties = maps.Clone(params.Properties)
			clone.Properties[key] = &jsonschema.Schema{Type: "integer", Description: "Ignored for task-owned commands. The background task controls the lifetime."}
			params = &clone
		}
	}
	wait := e.durableWait(name)
	e.item, err = functiontool.New(functiontool.Config{Name: name, Description: info.Description, InputSchema: params, IsLongRunning: wait},
		func(ctx agent.Context, _ map[string]any) (map[string]any, error) {
			req, err := s.guard.Claim(ctx, name)
			if err != nil {
				return nil, err
			}
			if req.ID == "" || req.TrustedBuiltin != e.trusted || req.MCPServer != e.source.Server || req.MCPTool != e.source.Original {
				return nil, harness.ErrPermissionDenied
			}
			dispatch, err := s.refreshContext(ctx, req)
			if err != nil {
				return nil, err
			}
			hostCtx := interaction.WithToolCallID(dispatch, req.ToolCallID)
			if s.cfg.Delegated || s.cfg.Request.Session.TeamControlled() || s.readOnly() {
				hostCtx = secrets.Disallow(hostCtx)
			} else {
				hostCtx = secrets.WithVault(hostCtx, s.cfg.Secrets)
				if req.CredentialScope != nil {
					fields, err := secrets.ApprovalFields(req)
					if err != nil {
						return nil, err
					}
					hostCtx = secrets.WithScopedCredentialGrant(hostCtx, secrets.CredentialScope(*req.CredentialScope), fields)
				}
			}
			if e.card.Name != "" {
				if err := s.remote.check(e); err != nil {
					return nil, err
				}
			}
			if name == "tool_search" || name == "mcp_discover" {
				return s.remote.search(hostCtx, req, ctx)
			}
			args, err := s.dispatchArguments(hostCtx, req)
			if err != nil {
				return nil, err
			}
			if args != string(req.Arguments) {
				hostCtx = secrets.WithPlaceholderUsed(hostCtx)
			}
			if e.trusted && name == "skill_edit" {
				hostCtx = interaction.WithConfirmedCall(hostCtx, name, args)
			}
			if e.trusted && name == "skill_manage" {
				hostCtx = s.guard.WithSkillReview(hostCtx)
			}
			switch t := e.base.(type) {
			case hosttool.TextTool:
				var output string
				if e.trusted && name == "invoke_acp_agent" {
					output, err = s.guard.InvokeACP(ctx, hostCtx, req, args, t.Run)
				} else {
					output, err = t.Run(hostCtx, args)
				}
				if wait {
					return s.waitResult(ctx, req, output, err)
				}
				if err != nil {
					if output == "" {
						if carrier, ok := err.(interface{ ToolResult() string }); ok {
							output = carrier.ToolResult()
						}
					}
					if output != "" {
						clean := secrets.MaskOutput(strings.ToValidUTF8(output, "\ufffd"))
						if recordErr := s.guard.RecordResult(ctx, []harness.Content{{Type: "text", Text: clean}}); recordErr != nil {
							return nil, recordErr
						}
					}
					return nil, maskedError(err)
				}
				return s.textResult(ctx, req, output)
			case hosttool.ContentTool:
				result, err := t.RunContent(hostCtx, args)
				if err != nil {
					if !s.teamResult(req) {
						errContent := result
						if len(errContent) == 0 {
							if carrier, ok := err.(hosttool.ContentError); ok {
								errContent = carrier.ToolContent()
							}
						}
						if len(errContent) > 0 {
							if recordErr := s.recordErrorContent(ctx, req, errContent); recordErr != nil {
								return nil, recordErr
							}
						}
					}
					return nil, s.enhancedError(req, err)
				}
				return s.enhancedResult(ctx, req, result)
			}
			return nil, harness.ErrPermissionDenied
		})
	if err != nil {
		return fmt.Errorf("host tool %s: %w", name, err)
	}
	if e.trusted && name == "secret_manage" {
		fn, ok := e.item.(mcpFunction)
		if !ok {
			return harness.ErrInvalidInput
		}
		e.item = secretFunction{fn}
	}
	return nil
}

type maskedErr struct {
	cause error
	msg   string
}

func (e maskedErr) Error() string { return e.msg }
func (e maskedErr) Unwrap() error { return e.cause }

func maskedError(err error) error {
	if err == nil {
		return nil
	}
	if clean := secrets.MaskOutput(err.Error()); clean != err.Error() {
		return maskedErr{cause: err, msg: clean}
	}
	return err
}

func (s *Set) lookup(name string) (*entry, error) {
	if e := s.local[name]; e != nil {
		return e, nil
	}
	if s.remote != nil {
		return s.remote.lookup(name)
	}
	return nil, harness.ErrPermissionDenied
}

func (s *Set) Source(_ agent.ReadonlyContext, name string) (guard.Source, error) {
	e, err := s.lookup(name)
	if err != nil {
		return guard.Source{}, err
	}
	return e.currentSource(), nil
}

func (e *entry) currentSource() guard.Source {
	e.mu.Lock()
	defer e.mu.Unlock()
	src := e.source
	if e.pinnedConnection != "" {
		src.Connection = e.pinnedConnection
	}
	return src
}
