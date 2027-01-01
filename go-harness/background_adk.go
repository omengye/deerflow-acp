package deerflow

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/agents"
	"github.com/omengye/deerflow-acp/go-harness/internal/background"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/provider"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/sessiondb"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
	hr "github.com/omengye/deerflow-acp/go-harness/internal/runtime"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
	"google.golang.org/adk/v2/session"
)

// Use the official SQLite implementation under the same writer transaction as
// the task lease check. A stale worker cannot append to a successor's history.
type workerSessions struct {
	session.Service
	host  *backgroundHost
	scope background.TaskScope
}

func (s workerSessions) AppendEvent(ctx context.Context, cur session.Session, event *session.Event) error {
	if event == nil || cur == nil {
		return harness.ErrInvalidInput
	}
	if event.Partial {
		return nil
	}
	tx, err := s.host.store.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.host.checkAttemptTx(ctx, tx, s.scope, false); err != nil {
		return err
	}
	owner, err := hr.RunEngineTx(ctx, tx, s.scope.Binding.TaskID)
	if err != nil {
		return err
	}
	if owner.Engine != EngineADK || owner.NativeSessionID != cur.ID() || owner.AppName != cur.AppName() || owner.UserID != cur.UserID() {
		return harness.ErrTaskOriginConflict
	}
	db, err := sessiondb.InTx(tx)
	if err != nil {
		return err
	}
	if err = db.AppendEvent(ctx, cur, event); err != nil {
		return err
	}
	return tx.Commit()
}

func (h *backgroundHost) adkWorker(ctx context.Context, cancel context.CancelFunc, release func(), resources *backgroundResourceAttempt, scope background.TaskScope, req harness.RunRequest, spec hr.BackgroundExecutionSpec, broker *hr.BackgroundInteractionAttempt) (*background.Attempt, error) {
	var packet struct {
		Handoff *harness.Delegation `json:"handoff"`
	}
	a := &background.Attempt{StructuredReport: json.Unmarshal([]byte(spec.OriginArguments), &packet) == nil && packet.Handoff != nil,
		JoinAndClose: func(context.Context) error {
			defer cancel()
			defer release()
			if h.assets != nil {
				return h.assets.AbortRun(req.RunID)
			}
			return nil
		}}
	if resources != nil {
		a.HostControls = resources.controls
	}
	if h.router == nil || spec.External != nil || spec.Role == nil || spec.Roles == nil || spec.Depth < 1 {
		return a, harness.ErrTaskOriginConflict
	}
	pinned, err := h.engine.WithRoleCatalog(spec.Roles)
	if err != nil {
		return a, err
	}
	role := *spec.Role
	inv := agents.Invocation{RootID: req.RootBudgetID, ID: "background/" + req.RunID, Depth: spec.Depth, Spec: role, ParentID: spec.ParentInvocationID}
	if spec.Version == 4 && spec.ParentTaskID != "" {
		inv.ParentID = "background/" + spec.ParentTaskID
	}
	if spec.Continuation != nil {
		inv.ID, err = h.specs.BackgroundContinuationRole(ctx, scope.Binding, spec)
		if err != nil {
			return a, err
		}
	}
	req.RoleTools, req.RoleSkills = &role.Tools, role.Skills
	req.Session.ReasoningEffort = role.ReasoningEffort
	admission, err := pinned.Admit(&req)
	if err != nil {
		return a, err
	}
	model, err := admission.ChildModel(role)
	if err != nil {
		return a, err
	}
	hooks := broker.Hooks()
	hooks.TaskWaitsEnabled = true
	if len(hooks.Cancellations) > 0 {
		return a, harness.ErrExecutionUnresumable
	}
	key := req.RunID + "/checkpoint"
	stage := func(ctx context.Context, c interaction.StagedExecutionCheckpoint) error {
		if c.ID != key {
			return harness.ErrCheckpointInvalid
		}
		if c.Remove {
			return background.StageADKCheckpoint(ctx, nil, nil)
		}
		var ids []string
		if len(c.Interrupts) > 0 {
			if err := broker.StageInterrupts(ctx, c.Interrupts); err != nil {
				return err
			}
			for _, b := range c.Interrupts {
				ids = append(ids, b.NativeInterruptID)
			}
		}
		if len(c.TaskWaits) > 0 {
			if err := broker.StageTaskWaits(ctx, c.TaskWaits); err != nil {
				return err
			}
			// A grant wakes a mixed batch first. Any outstanding task wait is
			// published again as its own frontier by the ADK confirmation pass.
			if len(c.Interrupts) == 0 {
				for _, w := range c.TaskWaits {
					ids = append(ids, w.NativeInterruptID)
				}
			}
		}
		return background.StageADKCheckpoint(ctx, c.Data, ids)
	}
	e := *h.router.adk
	e.TaskID = req.RunID
	e.Checkpoints = h.service.CheckpointsForAttempt()
	e.Sessions = workerSessions{e.Sessions, h, scope}
	e.PinContract = func(ctx context.Context, digest string) error {
		return h.specs.PinEngineContract(ctx, scope, digest, func(ctx context.Context, tx *sql.Tx, scope background.TaskScope) error {
			return h.checkAttemptTx(ctx, tx, scope, false)
		})
	}
	a.RunADK = func(run context.Context) (string, error) {
		hooks.StageCheckpoint = func(_ context.Context, c interaction.StagedExecutionCheckpoint) error {
			if background.DrainingADK(run) && !c.Remove && len(c.Interrupts)+len(c.TaskWaits) == 0 {
				cleanup, done := context.WithTimeout(context.WithoutCancel(run), 10*time.Second)
				defer done()
				return stage(cleanup, c)
			}
			return stage(run, c)
		}
		ctx := interaction.WithExecutionHooks(ctx, hooks)
		// The managed executor owns control delivery. Preserve the attempt-local
		// MCP, steering and broker context that was acquired by Open.
		stop := context.AfterFunc(run, cancel)
		defer stop()
		if err := run.Err(); err != nil {
			return "", err
		}
		waiting := false
		return pinned.WithWorkerRole(ctx, admission, inv, spec.Roles, func() bool { return waiting }, func(work context.Context, metrics *provider.Metrics) (string, error) {
			// Once the role is acquired, control interrupts its Runner, leaving
			// the role lifecycle alive to commit a verified drain suspension.
			if !stop() {
				return "", run.Err()
			}
			modelCtx, cancelModel := context.WithCancel(work)
			defer cancelModel()
			detach := context.AfterFunc(run, cancelModel)
			defer detach()
			e.Draining = func() bool { return background.DrainingADK(run) && work.Err() == nil }
			var answer string
			e.Open = func(ctx context.Context, b googleadk.Binding, req harness.RunRequest, state json.RawMessage, permission harness.PermissionHandler, emit harness.EventHandler) (out googleadk.Attempt, err error) {
				if len(state) == 0 {
					state = spec.Extension
				}
				ext, err := h.router.extensions(ctx, req, state)
				out.Cleanup = ext.Cleanup
				if err != nil {
					return out, err
				}
				bound, err := pinned.BindADK(ctx, req, admission, ext, emit)
				out.Cleanup = func() error {
					var e error
					if bound.Cleanup != nil {
						e = bound.Cleanup()
					}
					if ext.Cleanup != nil {
						e = errors.Join(e, ext.Cleanup())
					}
					return e
				}
				if err != nil {
					return out, err
				}
				if err = bound.CheckHistory(ctx, e.Sessions, b.AppName, b.UserID, b.NativeSessionID); err != nil {
					return out, err
				}
				tc := h.router.workerTools
				tc.Request, tc.Tools, tc.Policy, tc.Permission = req, ext.Tools, admission.Policy, permission
				tc.MCP, tc.MCPExposure, tc.MCPOrigin, tc.MCPHostRestore = ext.MCP, ext.MCPExposure, ext.MCPOrigin, ext.MCPHostRestore
				if ext.RoleToolFactory != nil {
					if tc.RoleTools, err = ext.RoleToolFactory(ctx); err != nil {
						return out, err
					}
				}
				if out.Tools, err = roleToolset(ctx, role, ext, tc); err != nil {
					return out, err
				}
				out.Instruction = model.Instruction + ext.InstructionAppend
				out.Route, out.Media, out.OutputLimit = model.Route, model.Media, model.OutputLimit
				out.Thinking, out.Efforts = model.Thinking, model.Efforts
				out.State, out.RoleID = ext.State, inv.ID
				out.Metrics, out.Compaction, out.BeforeModel = bound.Metrics, bound.Compaction, bound.BeforeModel
				if out.Metrics == nil {
					out.Metrics = metrics
				}
				out.MaxCalls = role.MaxTurns
				if out.MaxCalls == 0 {
					out.MaxCalls = h.router.workerTurns
				}
				if out.MaxCalls == 0 {
					out.MaxCalls = -1
				}
				if v := role.ModelSettings.Temperature; v != nil {
					temp := float32(*v)
					out.Temperature = &temp
				}
				out.Policy = []any{inv, model.Instruction, scope.Binding.ExecutionContract, tc.PermissionMode, tc.PermissionRules, tc.Policy}
				out.PostRun = func(_ context.Context, text string) error { answer = secrets.MaskOutput(text); return nil }
				return out, nil
			}
			var result harness.RunResult
			var err error
			if scope.Attempt == 1 {
				result, err = e.Run(modelCtx, req, broker.Publish, nil)
			} else {
				result, err = e.Resume(modelCtx, req, key, broker.Publish, nil)
			}
			if err != nil {
				return "", err
			}
			waiting = result.StopReason == "waiting_input" || result.StopReason == "suspended"
			if !waiting && (result.StopReason != "end_turn" || strings.TrimSpace(answer) == "") {
				return "", harness.ErrModelResponseInvalid
			}
			return answer, nil
		})
	}
	return a, nil
}
