package deerflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/agents"
	"github.com/omengye/deerflow-acp/go-harness/internal/assets"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	legacy "github.com/omengye/deerflow-acp/go-harness/internal/engine/eino"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/hosttools"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/provider"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/sessiondb"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
	hr "github.com/omengye/deerflow-acp/go-harness/internal/runtime"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
	"github.com/omengye/deerflow-acp/go-harness/internal/tools"
)

const (
	EngineADK  = hr.EngineADK
	EngineEino = hr.EngineEino
)

type EngineMigrationReport = hr.EngineMigrationReport

// The candidate build overrides this with the Go linker's -X option to
// exercise the same SDK and command tests with new ADK sessions. Explicit
// SDK choices, custom engines and persisted session owners take priority.
var defaultNewSessionEngine = EngineEino

// InspectEngineMigration reads a consistent inventory, without claiming work
// or opening the contents of prompts, tasks or checkpoints.
func (c *Client) InspectEngineMigration(ctx context.Context) (EngineMigrationReport, error) {
	done, err := c.operation()
	if err != nil {
		return EngineMigrationReport{}, err
	}
	defer done()
	return c.service.Store.InspectEngineMigration(ctx)
}

// ConversationHead returns the host cursor used for a compare-and-swap import.
func (c *Client) ConversationHead(ctx context.Context, id string) (string, error) {
	done, err := c.operation()
	if err != nil {
		return "", err
	}
	defer done()
	state, err := c.service.ConversationTurns(ctx, c.owner, id)
	return state.HeadEventID, err
}

// MigrateConversationToADK imports an idle conversation in one transaction.
// Never silently change engines in response to a model or tool failure.
func (c *Client) MigrateConversationToADK(ctx context.Context, id, expectedHeadEventID string) error {
	done, err := c.operation()
	if err != nil {
		return err
	}
	defer done()
	if c.baseCfg.NewSessionEngine != EngineADK || c.engine == nil {
		return harness.ErrPermissionDenied
	}
	_, err = c.service.MigrateConversationToADK(ctx, c.owner, id, expectedHeadEventID)
	return err
}

// RollbackConversationImport restores the previous owner only while both
// histories are unchanged and no new run has been admitted.
func (c *Client) RollbackConversationImport(ctx context.Context, id, expectedHeadEventID string) error {
	done, err := c.operation()
	if err != nil {
		return err
	}
	defer done()
	if c.engine == nil {
		return harness.ErrPermissionDenied
	}
	return c.service.RollbackConversationImport(ctx, c.owner, id, expectedHeadEventID)
}

// Keep the existing session resolver and model catalog during migration.
// Choosing a different default never changes the owner of an existing run.
type builtinRouter struct {
	*legacy.Engine
	adk         *googleadk.Engine
	store       *hr.Store
	extensions  extensionsForRun
	workerTools hosttools.Config
	workerTurns int
}

type extensionsForRun func(context.Context, harness.RunRequest, json.RawMessage) (legacy.RunExtensions, error)

func builtins(ctx context.Context, cfg Config, old *legacy.Engine, store *hr.Store, db *sqlite.Store, ledger *budget.Ledger, assets *assets.Store, extensions extensionsForRun) (harness.Engine, error) {
	selected := cfg.NewSessionEngine
	if selected != EngineEino && selected != EngineADK {
		return nil, fmt.Errorf("%w: unknown session engine", harness.ErrInvalidInput)
	}
	active, err := store.HasADKSessions(ctx)
	if err != nil {
		return nil, err
	}
	if !active && selected == EngineEino {
		return old, nil
	}
	sessions, err := sessiondb.New(db.DB())
	if err != nil {
		return nil, err
	}
	if err = store.SetDefaultEngine(selected); err != nil {
		return nil, err
	}
	router := &builtinRouter{Engine: old, store: store, extensions: extensions, workerTurns: cfg.MaxIterations,
		workerTools: hosttools.Config{Delegated: true, PermissionMode: cfg.PermissionMode, PermissionRules: cfg.PermissionRules, ToolImageImporter: assets, ToolOutputStore: assets, Secrets: cfg.secretVault}}
	router.adk = &googleadk.Engine{Sessions: sessions, Checkpoints: db, Receipts: store, Assets: assets, Ledger: ledger, Secrets: cfg.secretVault,
		Binding: func(ctx context.Context, req harness.RunRequest) (googleadk.Binding, error) {
			owner, err := router.owner(ctx, req)
			if err != nil {
				return googleadk.Binding{}, err
			}
			if owner.Engine != EngineADK {
				return googleadk.Binding{}, harness.ErrExecutionConflict
			}
			return googleadk.Binding{AppName: owner.AppName, UserID: owner.UserID, NativeSessionID: owner.NativeSessionID, Generation: owner.Generation}, nil
		},
		Open: func(ctx context.Context, b googleadk.Binding, req harness.RunRequest, pinned json.RawMessage, permission harness.PermissionHandler, emit harness.EventHandler) (googleadk.Attempt, error) {
			var out googleadk.Attempt
			engine := old
			hooks := interaction.FromContext(ctx)
			if hooks != nil && hooks.InputSource != nil {
				source := hooks.InputSource
				if source.Kind != "background_notification" || source.RoleContext != nil {
					return out, harness.ErrTaskOriginConflict
				}
				var err error
				ctx, engine, err = old.RestoreRoles(ctx, source.RoleCatalog)
				if err != nil {
					return out, err
				}
			} else if raw := googleadk.SavedRoleCatalog(ctx); len(raw) != 0 {
				var err error
				ctx, engine, err = old.RestoreRoles(ctx, raw)
				if err != nil {
					return out, err
				}
			}
			admission, err := engine.Admit(&req)
			if err != nil {
				return out, err
			}
			var ext legacy.RunExtensions
			if !req.Session.Coordinates() {
				ext, err = engine.ADKExtensions(ctx, req, admission, pinned, emit, extensions)
				out.Cleanup = ext.Cleanup
				if err != nil {
					return out, err
				}
				if source, ok := interaction.UserInput(ctx); ok && admission.Policy.Allows("ask_user_question") {
					question, err := tools.AskUserQuestionTool(req, source)
					if err != nil {
						return out, err
					}
					ext.Tools = append(ext.Tools, question)
				}
				more, err := tools.TaskContextTools(store, req)
				if err != nil {
					return out, err
				}
				ext.Tools = append(ext.Tools, more...)
			}
			bound, err := engine.BindADK(ctx, req, admission, ext, emit)
			if bound.Cleanup != nil {
				out.Cleanup = func() error {
					err := bound.Cleanup()
					if ext.Cleanup != nil {
						err = errors.Join(err, ext.Cleanup())
					}
					return err
				}
			}
			if err != nil {
				return out, err
			}
			out.BeforeModel, out.PostRun = bound.BeforeModel, bound.PostRun
			var closeGoal func() error
			out.Goal, out.GoalPlan, closeGoal, err = engine.ADKGoalPlan(ctx, req, admission, emit, sessions, b.AppName, b.UserID, b.NativeSessionID)
			if closeGoal != nil {
				prior := out.Cleanup
				out.Cleanup = func() error {
					err := closeGoal()
					if prior != nil {
						err = errors.Join(err, prior())
					}
					return err
				}
			}
			if err != nil {
				return out, err
			}
			if err = bound.CheckHistory(ctx, sessions, b.AppName, b.UserID, b.NativeSessionID); err != nil {
				return out, err
			}
			out.Compaction = bound.Compaction
			out.Metrics = bound.Metrics
			var state extensionState
			if len(ext.State) > 0 {
				if err = json.Unmarshal(ext.State, &state); err != nil {
					return out, err
				}
			}
			origin := ext.MCPOrigin
			if origin == "" {
				origin = state.MCPGeneration
			}
			// Admit already set req.RoleTools. Keep the host ceiling separate
			// for authenticated Team resources whose positive grant comes from
			// the review assignment, not from a role's general tool inventory.
			out.Tools, err = hosttools.New(ctx, hosttools.Config{Request: req, ToolImageImporter: assets, ToolOutputStore: assets, Tools: ext.Tools, MCP: ext.MCP, MCPExposure: ext.MCPExposure, MCPOrigin: origin, MCPHostRestore: ext.MCPHostRestore, Policy: cfg.ToolPolicy, PermissionMode: cfg.PermissionMode, PermissionRules: cfg.PermissionRules, Permission: permission, Secrets: cfg.secretVault})
			if err != nil {
				return out, err
			}
			if admission.Policy.Allows("write_todos") {
				if err = out.Tools.AddTodos(emit); err != nil {
					return out, err
				}
			}
			out.Route, out.Media, out.OutputLimit = admission.Route, admission.Media, admission.OutputLimit
			out.Thinking, out.Efforts = admission.Thinking, admission.Efforts
			out.State = ext.State
			out.MaxCalls = cfg.MaxIterations
			if out.MaxCalls == 0 {
				out.MaxCalls = -1
			}
			out.Instruction = admission.Instruction + ext.InstructionAppend + ext.ForegroundInstructionAppend + out.Goal
			out.Policy = []any{cfg.Instruction, cfg.PermissionMode, cfg.PermissionRules, admission.Policy, req.Session.ApprovalMode}
			if catalog, err := engine.RoleCatalog(); err != nil {
				return out, err
			} else if catalog != nil {
				out.RoleCatalog, err = json.Marshal(catalog)
				if err != nil {
					return out, err
				}
			}
			if err = router.bindRoles(ctx, req, b, cfg, admission, ext, &out, emit); err != nil {
				return out, err
			}
			return out, nil
		}}
	return router, nil
}

func (r *builtinRouter) owner(ctx context.Context, req harness.RunRequest) (hr.EngineBinding, error) {
	b, err := r.store.RunEngine(ctx, req.RunID)
	if err != nil {
		return b, err
	}
	current, err := r.store.SessionEngine(ctx, req.Session.ID)
	if err != nil {
		return b, err
	}
	if b != current {
		return b, harness.ErrExecutionConflict
	}
	return b, nil
}

func (r *builtinRouter) Run(ctx context.Context, req harness.RunRequest, emit harness.EventHandler, p harness.PermissionHandler) (harness.RunResult, error) {
	b, err := r.owner(ctx, req)
	if err != nil {
		return harness.RunResult{}, err
	}
	switch b.Engine {
	case EngineADK:
		if source := privateSource(ctx); source != nil {
			return r.continuePrivate(ctx, req, "", source, emit, p)
		}
		return r.adk.Run(ctx, req, emit, p)
	case EngineEino:
		return r.Engine.Run(ctx, req, emit, p)
	default:
		return harness.RunResult{}, harness.ErrExecutionConflict
	}
}

func (r *builtinRouter) Resume(ctx context.Context, req harness.RunRequest, key string, emit harness.EventHandler, p harness.PermissionHandler) (harness.RunResult, error) {
	b, err := r.owner(ctx, req)
	if err != nil {
		return harness.RunResult{}, err
	}
	switch b.Engine {
	case EngineADK:
		if source := privateSource(ctx); source != nil {
			return r.continuePrivate(ctx, req, key, source, emit, p)
		}
		return r.adk.Resume(ctx, req, key, emit, p)
	case EngineEino:
		return r.Engine.Resume(ctx, req, key, emit, p)
	default:
		return harness.RunResult{}, harness.ErrExecutionConflict
	}
}

func (router *builtinRouter) bindRoles(ctx context.Context, req harness.RunRequest, b googleadk.Binding, cfg Config, admission legacy.Admission, ext legacy.RunExtensions, out *googleadk.Attempt, emit harness.EventHandler) error {
	roles, err := admission.ForegroundRoles(req, ext.SkillNames, cfg.MaxIterations)
	if err != nil {
		return err
	}
	out.Roles = roles
	if len(roles) == 0 {
		return nil
	}
	graph, err := admission.ForegroundRoleContract()
	if err != nil {
		return err
	}
	if len(graph) > 0 {
		out.Policy = append(out.Policy, graph)
	}
	return router.bindChildren(ctx, req, b, cfg, admission, ext, out, emit, agents.Invocation{}, roles)
}

// The parent is supplied by the admitted worker lease or by the root
// session. A model can only select a direct edge of that parent's recipe.
func (router *builtinRouter) bindChildren(ctx context.Context, req harness.RunRequest, b googleadk.Binding, cfg Config, admission legacy.Admission, ext legacy.RunExtensions, out *googleadk.Attempt, emit harness.EventHandler, root agents.Invocation, roles map[string]agents.Spec, worker ...*googleadk.Engine) error {
	// Build one direct edge set for the selected parent. ADK owns each
	// invocation and tool dispatch; unselected descendants allocate nothing.
	hooks := interaction.FromContext(ctx)
	engine := router.adk
	if root.ID != "" {
		if len(worker) != 1 || worker[0] == nil || worker[0].WorkerRole.ID != root.ID || worker[0].TaskID != req.RunID {
			return harness.ErrPermissionDenied
		}
		engine = worker[0]
	}
	approval := req.Session.EffectiveApproval(cfg.PermissionMode)
	ask := approval == harness.ApprovalAsk
	// A mixed role can submit only through its own invocation-bound tools
	// and must be able to wait for the result within that same scope.
	mixed := func(spec agents.Spec) bool {
		return ext.RoleToolFactory != nil && len(spec.DelegateTo) > 0 &&
			admission.Policy.Allows("background_agent") && spec.Tools.Allows("background_agent") &&
			admission.Policy.Allows("task_wait") && spec.Tools.Allows("task_wait")
	}
	// An Auto session can still require the broker for an observation such
	// as view_image. Keep its read-only ceiling while providing a real
	// confirmation route. A child must never inherit the parent's decision.
	durable := hooks != nil && hooks.InputSource == nil && hooks.Broker != nil && hooks.StageCheckpoint != nil && !req.Session.TeamControlled() && (ask || approval == harness.ApprovalAuto || root.ID != "" || slices.ContainsFunc(slices.Collect(maps.Values(roles)), mixed))
	var bind func(*googleadk.Attempt, agents.Invocation, map[string]agents.Spec) error
	bind = func(frame *googleadk.Attempt, parent agents.Invocation, roles map[string]agents.Spec) error {
		tools := frame.Tools
		names := slices.Collect(maps.Keys(roles))
		driver := func(ctx context.Context, callID, role, prompt string, delivery *googleadk.RoleDelivery) (string, error) {
			spec, ok := roles[role]
			if !ok || callID == "" {
				return "", harness.ErrPermissionDenied
			}
			id := agents.ForegroundRoleID(req.RunID, parent.ID, callID)
			var opts []legacy.ForegroundRoleOptions
			if delivery != nil {
				opts = append(opts, legacy.ForegroundRoleOptions{CallID: callID, Resume: delivery.Resume(), Suspended: delivery.Suspended})
			}
			in := agents.Invocation{RootID: req.RootBudgetID, ID: id, ParentID: parent.ID, Depth: parent.Depth + 1, Spec: spec}
			return router.Engine.WithForegroundRole(ctx, admission, in, func(ctx context.Context, m *provider.Metrics) (string, error) {
				child := req
				child.Session.Model, child.Session.ReasoningEffort = spec.Model, spec.ReasoningEffort
				child.RoleSkills = spec.Skills
				child.RoleTools = &spec.Tools
				child.Input = nil
				model, err := admission.ChildModel(spec)
				if err != nil {
					return "", err
				}
				descendants, err := admission.ForegroundChildren(in)
				if err != nil {
					return "", err
				}
				// Protected tools require a durable approval route and a bounded
				// role policy. Never pass parent task-management or secret closures.
				read := harness.ToolPolicy{Allowlist: []string{}}
				for _, n := range []string{"read_file", "list_directory", "ls", "grep", "glob", "search_files", "read_tool_output", "task_status", "task_wait", "task_cancel", "skill", "read_skill_file", "view_image"} {
					if n == "task_cancel" && in.Depth > 1 {
						continue
					}
					if admission.Policy.Allows(n) && spec.Tools.Allows(n) {
						read.Allowlist = append(read.Allowlist, n)
					}
				}
				// An explicitly selected skill runner uses the pinned host skill,
				// never a raw shell tool or the parent's credential scope. The
				// tool verifies live role, execution policy and skill membership
				// again before preparation and before dispatch.
				if root.ID == "" && !child.Session.IsReadOnly() && child.Session.Mode != "plan" &&
					(approval == harness.ApprovalFullAccess || ask && delivery != nil) &&
					admission.Policy.Allows("skill_run") && admission.Policy.Allows("execute") &&
					spec.Tools.Allows("skill_run") && admission.ExplicitRoleTool(role, "skill_run") {
					read.Allowlist = append(read.Allowlist, "skill_run")
				}
				if delivery != nil && !child.Session.IsReadOnly() && child.Session.Mode != "plan" {
					if mixed(spec) && len(descendants) > 0 {
						read.Allowlist = append(read.Allowlist, "background_agent")
					}
					for _, n := range []string{"write_file", "edit_file", "str_replace", "execute", "present_files"} {
						confirm := root.ID != "" && slices.ContainsFunc(cfg.PermissionRules, func(r harness.PermissionRule) bool {
							return r.Tool == n && r.Action == harness.PermissionActionAsk && r.PathPattern == "" && r.CommandPrefix == "" && r.CommandPattern == ""
						})
						if admission.Policy.Allows(n) && spec.Tools.Allows(n) && (ask && admission.ExplicitRoleTool(role, n) || confirm) {
							read.Allowlist = append(read.Allowlist, n)
						}
					}
				}
				if len(descendants) > 0 {
					read.Allowlist = append(read.Allowlist, "task")
				}
				tc := hosttools.Config{Request: child, Tools: ext.Tools, Delegated: true, Policy: read, PermissionMode: cfg.PermissionMode, PermissionRules: cfg.PermissionRules, ToolImageImporter: router.workerTools.ToolImageImporter, ToolOutputStore: router.workerTools.ToolOutputStore,
					Permission: func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
						return harness.RejectOnce, nil
					}}
				if delivery != nil {
					tc.Permission = delivery.Authorize
					tc.ForegroundRole = ask
				}
				if ext.RoleToolFactory != nil {
					roleCtx := ctx
					if h := interaction.FromContext(ctx); h != nil && delivery == nil {
						hooks := *h
						hooks.TaskWaitsEnabled = false
						roleCtx = interaction.WithExecutionHooks(ctx, hooks)
					}
					tc.RoleTools, err = ext.RoleToolFactory(roleCtx)
					if err != nil {
						return "", err
					}
				}
				set, err := roleToolset(ctx, spec, ext, tc)
				if err != nil {
					return "", err
				}
				a := googleadk.Attempt{Route: model.Route, Instruction: model.Instruction, OutputLimit: model.OutputLimit, MaxCalls: out.MaxCalls, Tools: set, Media: model.Media, Thinking: model.Thinking, Efforts: model.Efforts, Metrics: m}
				if len(descendants) > 0 {
					if err = bind(&a, in, descendants); err != nil {
						return "", err
					}
				}
				return engine.RunRole(ctx, b, child, in, prompt, a, emit, legacy.BeginForegroundRoleIO, delivery)
			}, opts...)
		}
		if durable {
			frame.Foreground = engine.NewForeground(driver)
			return tools.AddDurableTask(parent, names, frame.Foreground.Start)
		}
		run := func(c context.Context, id, role, prompt string) (string, error) {
			return driver(c, id, role, prompt, nil)
		}
		if parent.ID == "" {
			return tools.AddTask(names, run)
		}
		return tools.AddReadOnlySubtask(parent, names, run)
	}
	return bind(out, root, roles)
}

// Resolve model tools against the child's model and use the role-specific
// snapshot even when an identically named tool is visible to the parent.
func roleToolset(ctx context.Context, role agents.Spec, ext legacy.RunExtensions, cfg hosttools.Config) (*hosttools.Set, error) {
	if cfg.Policy.Allows("view_image") && role.Tools.Allows("view_image") && ext.ModelToolFactory != nil {
		tools, err := ext.ModelToolFactory(ctx, role.Model)
		if err != nil {
			return nil, err
		}
		cfg.RoleTools = append(cfg.RoleTools, tools...)
	}
	if cfg.Policy.Allows("skill") && role.Tools.Allows("skill") && ext.RoleSkillTool != nil {
		reader, err := ext.RoleSkillTool(role.Skills)
		if err != nil {
			return nil, err
		}
		if reader != nil {
			cfg.RoleTools = append(cfg.RoleTools, reader)
		}
	}
	return hosttools.New(ctx, cfg)
}
