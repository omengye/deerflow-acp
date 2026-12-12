package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/acp"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/config"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/store"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

const noAnswer = "Member completed without a text answer."

// work advances one job until it finishes, blocks, or loses its connection.
// Every step is persisted first, so a later worker continues from the
// stored state instead of repeating a submission.
func (s *Service) work(ctx context.Context, j team.Job) {
	log := s.log.With("job", j.ID, "team", j.TeamID)
	members, err := s.store.Members(ctx, j.TeamID)
	if err != nil {
		log.Error("cannot read team members", "error", err)
		return
	}
	m, ok := store.FindMember(members, j.MemberID)
	if !ok {
		s.finish(ctx, j, team.StatusFailed, "", "The member is no longer part of this team")
		return
	}
	if j.Profile != "" {
		m.Profile = j.Profile
	}
	p, ok := s.cfg.Profiles[m.Profile]
	if !ok {
		s.openFailed(ctx, j, fmt.Sprintf("找不到成员节点 %q，请检查团队配置", m.Profile), true)
		return
	}
	// A request owns its conversation; a receipt returns to the conversation
	// of the turn that delegated.
	owner, err := s.store.Job(ctx, j.ScopeID)
	if err != nil || owner.MemberID != m.ID || owner.Root != j.Root {
		s.block(ctx, j, "Cannot identify the original isolated conversation")
		return
	}
	conversation := owner.SessionID
	if j.Kind == team.KindReceipt && conversation == "" {
		s.block(ctx, j, "The original requester conversation is unavailable")
		return
	}
	if j.SessionID != "" && j.SessionID != conversation {
		s.block(ctx, j, "The original member session is unavailable; inspect the admitted execution")
		return
	}
	c, err := s.connect(ctx, p)
	if err != nil {
		if ctx.Err() == nil {
			log.Warn("cannot connect member daemon", "profile", p.Name, "error", err)
			permanent := errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission)
			s.openFailed(ctx, j, "无法连接成员后台："+err.Error(), permanent)
		}
		return
	}
	if owner.ToolKey != "" && owner.ToolKey != p.ToolKey(conversation) {
		s.block(ctx, j, "成员连接已变更，请检查原任务的节点配置")
		return
	}
	sessionID, err := s.session(ctx, c, m, p, owner)
	if err != nil {
		if ctx.Err() == nil {
			log.Warn("cannot open member session", "member", m.Name, "error", err)
			note := "无法打开成员会话：" + err.Error()
			var rpc *acp.RPCError
			if errors.Is(err, acp.ErrTeamMode) {
				s.block(ctx, j, "The daemon did not confirm this request's isolated approval mode")
				return
			}
			if errors.As(err, &rpc) && rpc.Code == acp.SessionNotFound {
				s.block(ctx, j, "The original member session is unavailable; inspect the admitted execution")
				return
			}
			denied := errors.Is(err, errHTTPMCPDisabled) || errors.As(err, &rpc) && rpc.Kind() == "mcp_launch_denied"
			if denied {
				if p.UsesHTTPMCP(s.cfg) {
					urlPrefix := s.effectiveMCPURL(p)
					note = fmt.Sprintf("远程节点拒绝团队工具，请检查网关的 --mcp-allow-url-prefix %s", urlPrefix)
				} else {
					// The daemon trusts the MCP executable it found at startup;
					// replacing agent-team makes it a different file.
					note = "the member daemon does not allow the team tool server " + s.cfg.MCPCommand + "; start it with --mcp-allow-command for that path, and restart it after replacing agent-team"
					if p.DesktopRoot != "" {
						note = team.DesktopMCPDenied
					}
				}
			}
			permanent := denied || errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) ||
				errors.Is(err, team.ErrInvalid) || rpc != nil && rpc.Code == -32602
			s.openFailed(ctx, j, note, permanent)
		}
		return
	}
	if j.Error != "" {
		if err := s.store.ClearOpenFailures(ctx, j.ID); err != nil {
			log.Warn("cannot clear previous connection attempts", "error", err)
		}
		if j.Status != team.StatusQueued {
			_ = s.store.Note(ctx, j.ID, "")
		}
	}
	turn, err := c.client.Track(sessionID)
	if err != nil {
		log.Error("member session is already tracked", "error", err)
		return
	}
	defer func() {
		c.client.Untrack(sessionID, turn)
		s.release(c, m, sessionID, j.ScopeID)
	}()
	if j.Status == team.StatusQueued {
		if j, err = s.freeze(ctx, j, sessionID, p, c.client); err != nil || j.Status != team.StatusSubmitting {
			if err != nil {
				log.Error("cannot prepare job input", "error", err)
			}
			return
		}
	}
	if j.MessageID == "" {
		// Opening the connection can take long enough for a cancel to arrive.
		j, err = s.store.Job(ctx, j.ID)
		if err != nil || team.Terminal(j.Status) {
			return
		}
		var messageID string
		if j.Status == team.StatusCancelling {
			messageID = s.lookupCancelled(ctx, c, j)
			if messageID == "" {
				return
			}
		} else {
			messageID, err = c.client.Prompt(ctx, sessionID, j.Input, j.ID)
		}
		if err != nil {
			var rpc *acp.RPCError
			switch {
			case errors.As(err, &rpc) && rpc.Code == acp.SessionNotFound:
				s.forget(c, sessionID)
				s.block(ctx, j, "The original member session is unavailable; inspect the submitted request")
			case errors.As(err, &rpc):
				s.finish(ctx, j, team.StatusFailed, "", "The member rejected the request: "+rpc.Message)
			default:
				// The outcome is unknown; the same idempotency key resolves it later.
				log.Warn("prompt submission interrupted", "error", err)
			}
			return
		}
		if j, err = s.store.Admitted(ctx, j.ID, messageID, acp.RunID(messageID)); err != nil {
			log.Error("cannot record admitted prompt", "error", err)
			return
		}
		s.publishEvent(StreamEvent{Type: "state_changed", TeamID: j.TeamID, Root: j.Root, JobID: j.ID, Status: j.Status})
		log.Info("member run admitted", "member", m.Name, "run", j.RunID)
	}
	s.clearDelay(j)
	s.follow(ctx, c, turn, sessionID, j, p)
}

// A lost prompt response leaves both admission and tool use unknown. Only a
// read of the original session's durable key can prove it was never admitted.
func (s *Service) lookupCancelled(ctx context.Context, c *conn, j team.Job) string {
	if !c.client.Supports(acp.PromptLookupMethod) {
		s.block(ctx, j, "Cancellation needs a Bridge with prompt admission lookup; update it and restart serve")
		return ""
	}
	id, err := c.client.LookupPrompt(ctx, j.SessionID, j.ID)
	if err != nil {
		s.cancellationReadError(ctx, j, "cannot verify prompt admission", err)
		return ""
	}
	if id == "" {
		s.finish(ctx, j, team.StatusCancelled, "", "Request cancelled before admission")
	} else if acp.RunID(id) == "" {
		s.block(ctx, j, "The admitted message has no usable execution ID; inspect the member conversation")
		return ""
	}
	return id
}

// A transport interruption can be retried. A rejected read needs attention
// before the coordinator can safely decide the job's outcome.
func (s *Service) cancellationReadError(ctx context.Context, j team.Job, reason string, err error) {
	if ctx.Err() != nil {
		return
	}
	var rpc *acp.RPCError
	if errors.As(err, &rpc) {
		s.block(ctx, j, reason+": "+rpc.Message)
	} else {
		s.hold(ctx, j, reason+": "+err.Error())
	}
}

func (s *Service) freeze(ctx context.Context, j team.Job, sessionID string, p config.Profile, client *acp.Client) (team.Job, error) {
	shared, err := s.store.SharedContext(ctx, j.TeamID, j.Root)
	if err != nil {
		return j, err
	}
	everyone, err := s.store.AllMembers(ctx, j.TeamID)
	if err != nil {
		return j, err
	}
	if j.ID == j.Root {
		err = s.store.FillPlanContext(ctx, j.Root, &shared)
		if err != nil {
			return j, err
		}
	}
	input := team.Prompt(j, everyone, shared)
	coordinating := shared.Collaboration != nil && shared.Collaboration.Coordinating
	if j.ID == j.ScopeID && !coordinating && s.toolPermission(p) == config.PermissionAlways {
		policy, err := s.store.Policy(ctx, j.Root)
		if err != nil {
			return j, err
		}
		if policy.AllowsProfileTools() {
			mode, err := client.SetMemberTools(ctx, sessionID)
			if err != nil {
				s.openFailed(ctx, j, "无法启用成员工具权限："+err.Error(), errors.Is(err, acp.ErrTeamMode))
				return j, err
			}
			if p.IsRemote() {
				input = "For file changes, use paths relative to the gateway workspace.\n" + input
			}
			return s.store.FreezeWithTools(ctx, j.ID, sessionID, input, mode, p.ToolKey(sessionID))
		}
	}
	return s.store.Freeze(ctx, j.ID, sessionID, input)
}

// follow watches an admitted run until it ends. A run admitted on this
// connection reports its end live; any other run is checked through the
// daemon's durable execution record and resumed from its checkpoint.
func (s *Service) follow(ctx context.Context, c *conn, turn *acp.Turn, sessionID string, j team.Job, p config.Profile) {
	changed, unwatch := s.watch(j.ID, j.Root)
	defer unwatch()
	poll := time.NewTicker(s.Poll)
	defer poll.Stop()
	var (
		pending        *acp.PermissionRequest
		pendingVersion int64
		cancelSent     bool
		lastExec       time.Time
		resumed        chan resumeResult
		result         *resumeResult // received while waiting
		started        = time.Now()
		lastToolRev    uint64
	)
	for {
		current, err := s.store.Job(ctx, j.ID)
		if err != nil {
			return
		}
		j = current
		if team.Terminal(j.Status) || j.Status == team.StatusBlocked {
			return
		}
		if j.Status == team.StatusWaitingInput && s.stopping.Load() {
			// The next connection resumes at the tool boundary and asks again.
			s.log.Info("leaving the approval to the next start", "job", j.ID)
			return
		}
		observed := turn.Observed(j.MessageID)
		if observed || resumed != nil {
			if liveCalls, rev := turn.ToolCalls(); rev != lastToolRev {
				lastToolRev = rev
				converted := convertToolCalls(liveCalls)
				s.publishEvent(StreamEvent{
					Type:      "tool_calls",
					TeamID:    j.TeamID,
					Root:      j.Root,
					JobID:     j.ID,
					ToolCalls: converted,
				})
				if err := s.store.UpsertToolCalls(ctx, j.ID, converted); err != nil {
					s.log.Warn("cannot persist live tool calls", "job", j.ID, "error", err)
				}
			}
		}
		var capacity <-chan struct{}
		if j.Status == team.StatusCancelling {
			for req := turn.Permission(); req != nil; req = turn.Permission() {
				req.Reject()
				turn.Resolve(req)
			}
			pending = nil
			if !cancelSent && (observed || resumed != nil) {
				cancelSent = c.client.Cancel(sessionID) == nil
			}
		} else if pending == nil {
			if req := turn.Permission(); req != nil {
				pending, pendingVersion = s.permission(ctx, turn, j, req, p)
			}
		}
		if pending != nil && j.Decision == "" && !s.stopping.Load() && s.toolPermission(p) == config.PermissionAlways {
			// The user switched this profile while a file approval was open.
			if decided, err := s.store.Decide(ctx, j.ID, pending.Option("allow_once"), pendingVersion); err == nil {
				j = decided
			}
		}
		if pending != nil && j.Decision != "" && !s.stopping.Load() {
			if capacity = s.reserveSlot(j); capacity == nil {
				decision, err := s.store.TakeDecision(ctx, j.ID, pendingVersion)
				if err != nil {
					return
				}
				if decision == "" {
					s.freeSlot(j.ID)
					continue
				}
				if decision == "reject" || s.toolPermission(p) == config.PermissionDeny || !s.canApproveLocalFile(ctx, j, p, pending) || !pending.Select(decision) {
					pending.Reject()
				}
				turn.Resolve(pending)
				pending = nil
			}
		}
		if idle := turn.Idle(); idle != nil && turn.Observed(j.MessageID) {
			liveCalls, _ := turn.ToolCalls()
			s.ended(ctx, c, sessionID, j, idle.StopReason, idle.Error, turn.Answer(), turn.ToolsUsed(), liveCalls, true)
			return
		}
		if resumed != nil && result == nil {
			select {
			case r := <-resumed:
				result = &r
			default:
			}
		}
		if result != nil {
			r := *result
			resumed, result = nil, nil
			var rpc *acp.RPCError
			switch {
			case j.Status == team.StatusCancelling:
				lastExec = time.Time{} // cancellation raced with resume; read the daemon's outcome
			case errors.As(r.err, &rpc) && rpc.Code != acp.ExecutionConflict:
				s.abandon(ctx, c, sessionID, j, rpc)
				return
			case r.err != nil:
				s.log.Warn("resuming member run failed", "job", j.ID, "error", r.err)
			default:
				liveCalls, _ := turn.ToolCalls()
				s.ended(ctx, c, sessionID, j, r.stopReason, "", "", turn.ToolsUsed(), liveCalls, false)
				return
			}
		}
		if !observed && resumed == nil && pending == nil && time.Since(lastExec) >= s.ExecPoll {
			lastExec = time.Now()
			if done, ch := s.reconcile(ctx, c, sessionID, j, started); done {
				return
			} else if ch != nil {
				resumed = ch
			}
		}
		// Changes arrive from the live turn, the change feed (decisions and
		// cancellations, including from other processes), a resume that
		// ended, or the time to check an unobserved run; poll is a fallback.
		var execDue <-chan time.Time
		if !observed && resumed == nil && pending == nil {
			execDue = time.After(time.Until(lastExec.Add(s.ExecPoll)))
		}
		select {
		case <-ctx.Done():
			return
		case <-c.client.Done():
			return
		case <-turn.Changed():
		case <-changed:
		case <-capacity:
		case r := <-resumed:
			result = &r
		case <-execDue:
		case <-poll.C:
		}
	}
}

// abandon ends a job whose interrupted run the daemon refused to resume:
// an older daemon does so for any run whose session MCP connection ended, a
// current one when the team tool server changed (for example a different
// agent-team executable or database path). The run is
// cancelled in the daemon, which replays no tool and frees the member's
// conversation for its next job; the user decides whether to retry.
func (s *Service) abandon(ctx context.Context, c *conn, sessionID string, j team.Job, refusal *acp.RPCError) {
	s.log.Warn("member run cannot resume", "job", j.ID, "error", refusal)
	if c.client.Supports(acp.ExecutionCancelMethod) {
		exec, err := c.client.Execution(ctx, sessionID, j.RunID)
		if err == nil && exec.Status == "waiting_input" {
			err = c.client.CancelExecution(ctx, sessionID, j.RunID, exec.Version)
		}
		if err != nil {
			s.log.Warn("cannot cancel the interrupted member run", "job", j.ID, "error", err)
		}
	}
	s.ended(ctx, c, sessionID, j, "interrupted", "it cannot resume ("+refusal.Message+"); no tool was replayed. Submit the task again to retry it", "", false, nil, false)
}

type resumeResult struct {
	stopReason string
	err        error
}

// reconcile settles a run this connection did not see start, such as one
// admitted before a restart. A waiting run is resumed from its checkpoint;
// its approval requests then follow the profile's permission policy again.
func (s *Service) reconcile(ctx context.Context, c *conn, sessionID string, j team.Job, started time.Time) (bool, chan resumeResult) {
	if !c.client.Supports(acp.ExecutionGetMethod) {
		if time.Since(started) > 3*s.ExecPoll {
			s.block(ctx, j, "The member daemon does not report durable executions, so this run's outcome is unknown; inspect the member conversation")
			return true, nil
		}
		return false, nil
	}
	exec, err := c.client.Execution(ctx, sessionID, j.RunID)
	if err != nil {
		var rpc *acp.RPCError
		if errors.As(err, &rpc) {
			s.block(ctx, j, "The member run could not be found: "+rpc.Message)
			return true, nil
		}
		return false, nil
	}
	if j.Status == team.StatusCancelling {
		switch exec.Status {
		case "running":
			_ = c.client.Cancel(sessionID)
			return false, nil
		case "waiting_input", "needs_reconciliation":
			if !c.client.Supports(acp.ExecutionCancelMethod) {
				s.block(ctx, j, "The daemon cannot cancel this saved execution; inspect the member conversation")
				return true, nil
			}
			err := c.client.CancelExecution(ctx, sessionID, j.RunID, exec.Version)
			var rpc *acp.RPCError
			if errors.As(err, &rpc) && rpc.Code != acp.ExecutionConflict {
				s.block(ctx, j, "The daemon could not cancel this execution: "+rpc.Message)
				return true, nil
			}
			return false, nil // read the durable outcome, including after a version conflict
		}
	}
	switch exec.Status {
	case "completed", "cancelled", "failed":
		s.ended(ctx, c, sessionID, j, map[string]string{"completed": "end_turn", "cancelled": "cancelled", "failed": "error"}[exec.Status], exec.BlockedReason, "", false, nil, false)
		return true, nil
	case "needs_reconciliation":
		s.block(ctx, j, "The member run needs reconciliation in its conversation: "+exec.BlockedReason)
		return true, nil
	case "waiting_input":
		if !exec.Resumable {
			s.block(ctx, j, "The member run cannot resume safely; inspect its conversation")
			return true, nil
		}
		if !c.client.Supports(acp.ExecutionResumeMethod) {
			s.block(ctx, j, "The member run waits for input that this connection cannot resume; inspect its conversation")
			return true, nil
		}
		// A decision asked for before the interruption no longer applies; a
		// resumed run asks again.
		if s.reserveSlot(j) != nil {
			return false, nil
		}
		if resumed, err := s.store.Resumed(ctx, j.ID); err != nil || resumed.Status != team.StatusRunning {
			s.freeSlot(j.ID)
			return false, nil
		}
		ch := make(chan resumeResult, 1)
		go func() {
			reason, err := c.client.ResumeExecution(ctx, sessionID, j.RunID, exec.Version)
			ch <- resumeResult{reason, err}
		}()
		s.log.Info("resuming member run", "job", j.ID, "run", j.RunID)
		return false, ch
	}
	return false, nil
}

// The desktop may edit a profile while an independently launched coordinator
// is running. Only its permission can be reloaded for an existing workspace.
func (s *Service) toolPermission(p config.Profile) string {
	if s.cfg.Path == "" {
		return p.Permission
	}
	cfg, err := config.Load(s.cfg.Path)
	if err != nil || cfg.Database != s.cfg.Database {
		return config.PermissionDeny
	}
	current, ok := cfg.Profiles[p.Name]
	if !ok || current.ToolKey("") != p.ToolKey("") {
		return config.PermissionDeny
	}
	return current.Permission
}

// Only local, explicitly granted files can request a manual decision.
func (s *Service) canApproveLocalFile(ctx context.Context, j team.Job, p config.Profile, req *acp.PermissionRequest) bool {
	if p.IsRemote() {
		return false
	}
	path, key := writeTarget(p, req)
	if key == "" {
		return false
	}
	ok, err := s.store.Writable(ctx, j, path, key)
	return ok && err == nil
}

func writeTarget(p config.Profile, req *acp.PermissionRequest) (string, string) {
	origin := req.Meta.DeerFlow
	if origin.MCPServer != "" || origin.MCPTool != "" || (req.Title != "write_file" && req.Title != "edit_file") {
		return "", ""
	}
	var subject struct {
		Type     string
		ToolCall struct {
			Title    string
			RawInput struct{ Path string }
		}
	}
	if json.Unmarshal(req.Subject, &subject) != nil || subject.Type != "tool_call" || subject.ToolCall.Title != "" && subject.ToolCall.Title != req.Title {
		return "", ""
	}
	path := subject.ToolCall.RawInput.Path
	if p.IsRemote() {
		if req.SessionID == "" || !team.ValidArtifactPath(path) {
			return "", ""
		}
		return path, p.GatewayKey(req.SessionID)
	}
	key, err := team.ArtifactKey(p.Workspace, path)
	if err != nil {
		return "", ""
	}
	return path, key
}

// permission decides a tool approval request. The daemon asks before every
// MCP tool; the team tools are the coordinator's own, bounded by its rules
// and bound to this conversation, so they are allowed once without the user.
// Recheck the profile and scope for each automated one-use decision.
func (s *Service) permission(ctx context.Context, turn *acp.Turn, j team.Job, req *acp.PermissionRequest, p config.Profile) (*acp.PermissionRequest, int64) {
	if isTeamTool(req) {
		if id := req.Option("allow_once"); id != "" && req.Select(id) {
			turn.Resolve(req)
			return nil, 0
		}
	}
	permission := s.toolPermission(p)
	once := req.Option("allow_once")
	if permission == config.PermissionAlways && once != "" && req.SessionID == j.SessionID {
		if s.store.AutoApproveTool(ctx, j, p.ToolKey(req.SessionID), req.Title) == nil && req.Select(once) {
			turn.Resolve(req)
			return nil, 0
		}
		// File-only tasks created before the upgrade can still finish.
		target, key := writeTarget(p, req)
		if key != "" && s.store.AutoApprove(ctx, j, target, key, req.Title) == nil && req.Select(once) {
			turn.Resolve(req)
			return nil, 0
		}
	}
	if permission == config.PermissionAsk && once != "" && s.canApproveLocalFile(ctx, j, p, req) {
		if snapshot, err := s.store.Task(ctx, j.Root); err == nil {
			var options []acp.PermissionOption
			for _, o := range req.Options {
				if o.Kind == "allow_once" {
					options = append(options, o)
				}
			}
			summary, _ := json.Marshal(map[string]any{"title": req.Title, "description": req.Description, "subject": req.Subject, "options": options})
			if waiting, err := s.store.WaitForInput(ctx, j.ID, string(summary), snapshot.Policy.Revision); err == nil && waiting.Status == team.StatusWaitingInput {
				s.freeSlot(j.ID)
				s.publishEvent(StreamEvent{Type: "state_changed", TeamID: j.TeamID, Root: j.Root, JobID: j.ID, Status: waiting.Status})
				s.log.Info("member run waits for approval", "job", j.ID, "title", req.Title)
				return req, waiting.ApprovalVersion
			}
		}
	}
	req.Reject()
	turn.Resolve(req)
	return nil, 0
}

// ended records a finished member run. Only a normal end of turn completes
// a request; the answer is the run's last assistant message. History fills in an answer the live
// updates missed and tells whether an unsuccessful run had started tools,
// which a retry would repeat.
func (s *Service) ended(ctx context.Context, c *conn, sessionID string, j team.Job, stopReason, errText, answer string, tools bool, liveCalls []acp.ToolCall, observed bool) {
	needAnswer := strings.TrimSpace(answer) == "" && stopReason != "cancelled"
	needCalls := !observed || hasOpenToolCalls(liveCalls) || (tools && len(liveCalls) == 0)
	needHistory := needAnswer || !tools && stopReason != "end_turn"
	hasHistory := c.client.Supports(acp.HistoryListMethod) && j.RunID != ""
	if needHistory && !hasHistory && j.Status == team.StatusCancelling {
		s.block(ctx, j, "Cancellation needs execution history to verify the outcome and tool use")
		return
	}
	var histCalls []acp.ToolCall
	if (needHistory || needCalls) && hasHistory {
		if text, used, calls, err := c.client.RunSummary(ctx, sessionID, j.RunID); err == nil {
			if needAnswer {
				answer = text
			}
			tools = tools || used || len(calls) > 0
			histCalls = calls
		} else if needHistory && j.Status == team.StatusCancelling {
			s.cancellationReadError(ctx, j, "cannot verify the cancelled request's history", err)
			return
		}
	}
	finalCalls := convertToolCalls(mergeToolCalls(liveCalls, histCalls))
	if len(finalCalls) > 0 {
		tools = true
		if err := s.store.UpsertToolCalls(context.WithoutCancel(ctx), j.ID, finalCalls); err != nil {
			s.log.Error("cannot record tool calls", "job", j.ID, "error", err)
		}
		s.publishEvent(StreamEvent{
			Type:      "tool_calls",
			TeamID:    j.TeamID,
			Root:      j.Root,
			JobID:     j.ID,
			ToolCalls: finalCalls,
		})
	}
	if tools {
		if err := s.store.ToolsUsed(context.WithoutCancel(ctx), j.ID); err != nil {
			s.log.Error("cannot record tool use", "job", j.ID, "error", err)
			return
		}
	}
	switch stopReason {
	case "end_turn":
		if strings.TrimSpace(answer) == "" {
			answer = noAnswer
		}
		s.finish(ctx, j, team.StatusCompleted, answer, "")
	case "cancelled":
		s.finish(ctx, j, team.StatusCancelled, "", "Request cancelled; the member conversation keeps its checkpoint")
	default:
		detail := "The member run ended with " + stopReason
		if errText != "" {
			detail += ": " + errText
		}
		s.finish(ctx, j, team.StatusFailed, strings.TrimSpace(answer), detail)
	}
}

func hasOpenToolCalls(calls []acp.ToolCall) bool {
	for _, c := range calls {
		if c.Status != "completed" && c.Status != "failed" {
			return true
		}
	}
	return false
}

func convertToolCalls(calls []acp.ToolCall) []team.ToolCall {
	if len(calls) == 0 {
		return nil
	}
	if len(calls) > team.MaxJobToolCalls {
		calls = calls[:team.MaxJobToolCalls]
	}
	out := make([]team.ToolCall, 0, len(calls))
	for i, c := range calls {
		out = append(out, team.ToolCall{
			Seq:          int64(i + 1),
			CallID:       c.CallID,
			Name:         c.Name,
			Status:       c.Status,
			ReceiptState: c.ReceiptState,
			Summary:      c.Summary,
			Error:        c.Error,
			StartedAt:    c.StartedAt,
			CompletedAt:  c.CompletedAt,
		})
	}
	return out
}

func mergeToolCalls(live, history []acp.ToolCall) []acp.ToolCall {
	if len(live) == 0 {
		return history
	}
	if len(history) == 0 {
		return live
	}
	order := make([]string, 0, len(live)+len(history))
	byID := make(map[string]*acp.ToolCall, len(live)+len(history))
	mergeOne := func(src acp.ToolCall, preferTerminal bool) {
		if src.CallID == "" {
			return
		}
		dst, ok := byID[src.CallID]
		if !ok {
			if len(order) >= team.MaxJobToolCalls {
				return
			}
			cp := src
			byID[src.CallID] = &cp
			order = append(order, src.CallID)
			return
		}
		if src.Name != "" && (dst.Name == "" || preferTerminal) {
			dst.Name = src.Name
		}
		if src.Summary != "" && dst.Summary == "" {
			dst.Summary = src.Summary
		}
		srcTerminal := src.Status == "completed" || src.Status == "failed"
		dstTerminal := dst.Status == "completed" || dst.Status == "failed"
		if src.Status != "" && (!dstTerminal || (preferTerminal && srcTerminal)) {
			dst.Status = src.Status
		}
		if src.ReceiptState != "" && (dst.ReceiptState == "" || preferTerminal) {
			dst.ReceiptState = src.ReceiptState
		}
		if src.Error != "" && (dst.Error == "" || preferTerminal) {
			dst.Error = src.Error
		}
		if src.StartedAt != nil && (dst.StartedAt == nil || src.StartedAt.Before(*dst.StartedAt)) {
			t := *src.StartedAt
			dst.StartedAt = &t
		}
		if src.CompletedAt != nil && (dst.CompletedAt == nil || preferTerminal) {
			t := *src.CompletedAt
			dst.CompletedAt = &t
		}
	}
	// History gives canonical order across reconnects; live fills timestamps & real-time updates.
	for _, c := range history {
		mergeOne(c, true)
	}
	for _, c := range live {
		mergeOne(c, false)
	}
	out := make([]acp.ToolCall, 0, len(order))
	for _, id := range order {
		out = append(out, *byID[id])
	}
	return out
}

func (s *Service) finish(ctx context.Context, j team.Job, status, answer, errText string) {
	errText, _ = team.Truncate(errText, 2000)
	if _, err := s.store.Finish(context.WithoutCancel(ctx), j.ID, status, answer, errText); err != nil {
		s.log.Error("cannot record job result", "job", j.ID, "error", err)
		return
	}
	// Detaching an idle session may wait for the network. Only its own
	// conversation remains occupied during that cleanup.
	s.freeSlot(j.ID)
	s.publishEvent(StreamEvent{Type: "state_changed", TeamID: j.TeamID, Root: j.Root, JobID: j.ID, Status: status})
	s.log.Info("job finished", "job", j.ID, "status", status)
}

func (s *Service) block(ctx context.Context, j team.Job, reason string) {
	if _, err := s.store.Block(context.WithoutCancel(ctx), j.ID, reason); err != nil {
		s.log.Error("cannot block job", "job", j.ID, "error", err)
	} else {
		s.publishEvent(StreamEvent{Type: "state_changed", TeamID: j.TeamID, Root: j.Root, JobID: j.ID, Status: team.StatusBlocked})
	}
	s.log.Warn("job blocked", "job", j.ID, "reason", reason)
}

// A queued request has no prompt on the member. Once admission is possible,
// keep its original idempotency key and require reconciliation, never replay.
func (s *Service) openFailed(ctx context.Context, j team.Job, reason string, permanent bool) {
	const maxRetries = 3
	n, err := s.store.RecordOpenFailure(context.WithoutCancel(ctx), j.ID)
	if err != nil {
		s.log.Error("cannot record connection attempt", "job", j.ID, "error", err)
		s.delay(j)
		return
	}
	if n == 0 {
		s.hold(ctx, j, reason)
		return
	}
	if !permanent && n <= maxRetries {
		s.hold(ctx, j, fmt.Sprintf("连接暂时失败，准备第 %d/%d 次重试。%s", n, maxRetries, reason))
		return
	}
	if !permanent {
		reason = fmt.Sprintf("重试 %d 次后仍然无法连接。%s", maxRetries, reason)
	}
	if j.Status == team.StatusQueued && j.SessionID == "" && j.MessageID == "" {
		s.finish(ctx, j, team.StatusFailed, "", reason)
	} else {
		s.block(ctx, j, "请先核对已提交的任务，避免重复执行。"+reason)
	}
}

// hold keeps a job in place with a visible reason and retries later.
func (s *Service) hold(ctx context.Context, j team.Job, reason string) {
	reason, _ = team.Truncate(reason, 500)
	_ = s.store.Note(context.WithoutCancel(ctx), j.ID, reason)
	s.delay(j)
}
