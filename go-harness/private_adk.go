package deerflow

import (
	"context"
	"encoding/json"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/agents"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/provider"
	hostengine "github.com/omengye/deerflow-acp/go-harness/internal/engine/host"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
)

func privateSource(ctx context.Context) *interaction.ExecutionInputSource {
	if h := interaction.FromContext(ctx); h != nil && h.InputSource != nil && h.InputSource.RoleContext != nil {
		return h.InputSource
	}
	return nil
}

// A notification is a new execution on the original private ADK history.
// The host reuses the role's registration and publishes only its summary.
func (r *builtinRouter) continuePrivate(ctx context.Context, req harness.RunRequest, key string, source *interaction.ExecutionInputSource, emit harness.EventHandler, live harness.PermissionHandler) (res harness.RunResult, err error) {
	state := source.RoleContext
	inv := state.Invocation
	role := inv.Spec
	broker, ok := interaction.FromContext(ctx).Broker.(interaction.RoleContextBroker)
	if !ok || source.Kind != "background_notification" || state.SessionID != req.Session.ID || inv.ID == "" || inv.RootID != req.RootBudgetID || emit == nil {
		return res, harness.ErrTaskOriginConflict
	}
	ctx, pinned, err := r.RestoreRoles(ctx, source.RoleCatalog)
	if err != nil {
		return res, err
	}
	catalog, err := pinned.RoleCatalog()
	if err != nil {
		return res, err
	}
	admission, err := pinned.Admit(&req)
	if err != nil {
		return res, err
	}
	model, err := admission.ChildModel(role)
	if err != nil {
		return res, err
	}
	req.Session.Model, req.Session.ReasoningEffort = role.Model, role.ReasoningEffort
	req.RoleTools, req.RoleSkills = &role.Tools, role.Skills
	report := func(c context.Context, ev harness.RunEvent) error {
		ev.AgentName = role.Name
		return emit(c, ev)
	}
	_, err = pinned.WithWorkerRole(ctx, admission, inv, catalog, func() bool { return res.StopReason == "waiting_input" }, func(work context.Context, metrics *provider.Metrics) (string, error) {
		work = secrets.Disallow(work)
		e := *r.adk
		e.Binding = func(c context.Context, q harness.RunRequest) (googleadk.Binding, error) {
			b, err := r.adk.Binding(c, q)
			if err != nil {
				return b, err
			}
			if key == "" {
				if err = r.store.CheckPrivateHistory(c, q.RunID, *state); err != nil {
					return b, err
				}
			}
			b.NativeSessionID = agents.PrivateSessionID(b.NativeSessionID, inv.ID)
			return b, nil
		}
		var answer string
		e.Open = func(c context.Context, b googleadk.Binding, q harness.RunRequest, snap json.RawMessage, permission harness.PermissionHandler, _ harness.EventHandler) (out googleadk.Attempt, err error) {
			ext, err := r.extensions(c, q, snap)
			out.Cleanup = ext.Cleanup
			if err != nil {
				return out, err
			}
			tc := r.workerTools
			tc.Secrets = nil
			tc.Request, tc.Tools, tc.Permission = q, ext.Tools, permission
			tc.Policy = harness.ToolPolicy{Allowlist: []string{}}
			for _, n := range []string{"read_file", "list_directory", "ls", "grep", "glob", "search_files", "read_tool_output", "task_status", "task_wait", "skill", "read_skill_file", "view_image", "write_file", "edit_file", "str_replace", "execute"} {
				if role.Tools.Allows(n) && admission.Policy.Allows(n) {
					tc.Policy.Allowlist = append(tc.Policy.Allowlist, n)
				}
			}
			if ext.RoleToolFactory != nil {
				tc.RoleTools, err = ext.RoleToolFactory(c)
				if err != nil {
					return out, err
				}
			}
			if out.Tools, err = roleToolset(c, role, ext, tc); err != nil {
				return out, err
			}
			out.State, out.RoleCatalog, out.RoleID = ext.State, source.RoleCatalog, inv.ID
			out.Route, out.Media, out.OutputLimit = model.Route, model.Media, model.OutputLimit
			out.Thinking, out.Efforts = model.Thinking, model.Efforts
			out.Instruction, out.Metrics = model.Instruction, metrics
			out.MaxCalls = role.MaxTurns
			if out.MaxCalls == 0 {
				out.MaxCalls = r.workerTurns
			}
			if out.MaxCalls == 0 {
				out.MaxCalls = -1
			}
			if v := role.ModelSettings.Temperature; v != nil {
				temp := float32(*v)
				out.Temperature = &temp
			}
			out.Policy = []any{inv, source.SHA, model.Instruction, tc.PermissionMode, tc.PermissionRules, tc.Policy}
			out.AcquireRoleIO = hostengine.BeginForegroundRoleIO
			out.PostRun = func(c context.Context, text string) error {
				answer = secrets.MaskOutput(text)
				return broker.StageRoleContext(c, interaction.RoleContext{Invocation: inv, SessionID: q.Session.ID, RunID: q.RunID})
			}
			return out, nil
		}
		var runErr error
		if key == "" {
			res, runErr = e.Run(work, req, report, live)
		} else {
			res, runErr = e.Resume(work, req, key, report, live)
		}
		return answer, runErr
	})
	if ctx.Err() == nil && provider.OnlyModelFailure(err) {
		err = &interaction.RoleContinuationFailure{Cause: err}
	}
	return res, err
}
