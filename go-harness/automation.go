package deerflow

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/automation"
	"github.com/omengye/deerflow-acp/go-harness/internal/channels"
	"github.com/omengye/deerflow-acp/go-harness/internal/localhost"
	hr "github.com/omengye/deerflow-acp/go-harness/internal/runtime"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
	"github.com/omengye/deerflow-acp/go-harness/internal/session"
	"github.com/omengye/deerflow-acp/go-harness/internal/wechat"
)

type WeChatConfig = wechat.Config

// Each background dispatch gets an owner lease. It never steals a desktop
// session, increases permission policy, or resumes an interrupted execution.
func (c *Client) unattended(ctx context.Context, existing, workspace, prompt, approval string, bind func(string) error) (out automation.Outcome, err error) {
	out, _, err = c.unattendedWithEvents(ctx, existing, workspace, prompt, approval, bind, nil)
	return out, err
}

func (c *Client) unattendedWithEvents(ctx context.Context, existing, workspace, prompt, approval string, bind func(string) error, observe harness.EventHandler) (out automation.Outcome, execution *harness.ExecutionState, err error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	_, botBridged := channels.BotBridgeFromContext(ctx)
	owner := hr.NewID()
	defer func() {
		err = errors.Join(err, c.service.Disconnect(context.Background(), owner))
		if botBridged && out.SessionID != "" {
			c.service.NotifySessionChanged(out.SessionID)
		}
	}()
	var x harness.Session
	if existing == "" {
		if botBridged {
			home, homeErr := c.service.Store.PersonalHome(ctx)
			if homeErr != nil {
				return out, nil, homeErr
			}
			created, newErr := c.service.NewPersonalTopic(ctx, workspace, approval, home.Revision)
			if newErr != nil {
				return out, nil, newErr
			}
			x, err = c.service.LoadIdleForBotChannel(ctx, owner, created.MainSessionID, workspace, false, nil)
		} else {
			x, err = c.service.NewSession(ctx, owner, workspace)
		}
	} else if botBridged {
		x, err = c.service.LoadIdleForBotChannel(ctx, owner, existing, workspace, false, nil)
	} else {
		x, err = c.service.Load(ctx, owner, existing, workspace, false, nil)
	}
	if err != nil {
		return out, nil, err
	}
	// An open checkpoint retains its original source and approval decision.
	if existing != "" {
		state, stateErr := c.service.Execution(ctx, owner, x.ID, "")
		if stateErr != nil && !errors.Is(stateErr, harness.ErrNotFound) {
			return out, nil, stateErr
		}
		if stateErr == nil && (state.Status == harness.ExecutionWaitingInput || state.Status == harness.ExecutionSuspending || state.Status == harness.ExecutionResuming) {
			if automation.OccurrenceID(ctx) != "" {
				return skippedWaitingSchedule(), nil, nil
			}
			out.SessionID = x.ID
			out.Status = "needs_attention"
			return out, &state, bind(x.ID)
		}
	}
	if botBridged {
		// Pin the dispatch identity on this run only. The topic remains a
		// desktop session, including when the two modes happen to be equal.
		var scope string
		if d, ok := channels.DispatchFromContext(ctx); ok {
			scope, err = c.channels.ApprovalScope(d)
			if err != nil {
				return out, nil, err
			}
		}
		ctx = hr.WithBotChannelApproval(ctx, approval, scope)
	} else {
		// Do not publish a session with the desktop's default permissions.
		if err = c.setAutomationApproval(ctx, owner, x, approval); err != nil {
			return out, nil, err
		}
	}
	out.SessionID = x.ID
	if err = bind(x.ID); err != nil {
		return out, nil, err
	}
	var mu sync.Mutex
	var answer strings.Builder
	var fallbackAnswer strings.Builder
	var toolCalls int
	var lastPhase string
	attachments := channelAttachments{session: x.ID}
	schedID, _ := ctx.Value(scheduledRunKey{}).(string)
	occID := automation.OccurrenceID(ctx)
	emit := func(eventCtx context.Context, e harness.RunEvent) error {
		attachments.observe(e)
		switch e.Kind {
		case "text_delta":
			mu.Lock()
			if e.AgentName == "" || e.AgentName == "deerflow" {
				if answer.Len() < 16000 {
					answer.WriteString(e.Text[:min(len(e.Text), 16000-answer.Len())])
				}
			} else if fallbackAnswer.Len() < 16000 {
				fallbackAnswer.WriteString(e.Text[:min(len(e.Text), 16000-fallbackAnswer.Len())])
			}
			changed := lastPhase != "responding"
			if changed {
				lastPhase = "responding"
			}
			calls := toolCalls
			mu.Unlock()
			if changed {
				automation.ReportProgress(ctx, automation.LiveProgress{ToolCalls: calls, Phase: "responding"})
			}
		case "reasoning_delta":
			mu.Lock()
			changed := lastPhase != "thinking"
			if changed {
				lastPhase = "thinking"
			}
			calls := toolCalls
			mu.Unlock()
			if changed {
				automation.ReportProgress(ctx, automation.LiveProgress{ToolCalls: calls, Phase: "thinking"})
			}
		case "tool_start":
			mu.Lock()
			toolCalls++
			lastPhase = "tool"
			calls := toolCalls
			mu.Unlock()
			automation.ReportProgress(ctx, automation.LiveProgress{ToolCalls: calls, Phase: "tool", CurrentTool: e.ToolName})
		}
		if occID != "" && c.scheduleEvents != nil {
			if view, ok := projectScheduleEvent(e.Sequence, e); ok {
				c.publishLiveOccurrenceEvent(schedID, occID, view)
			}
		}
		if observe != nil {
			return observe(eventCtx, e)
		}
		return nil
	}
	// Suspend for desktop review on an unremembered request. A missing
	// handler would reject the operation and lose the resumable checkpoint.
	approve := func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
		return harness.PermissionCancelled, nil
	}
	channels.StartFeedback(ctx)
	if occID != "" {
		ctx = withScheduleRunAdmission(ctx, schedID, occID)
	} else {
		ctx = c.withChannelRunAdmission(ctx)
	}
	input := channels.InboundContentFromContext(ctx)
	if len(input) == 0 {
		input = []harness.Content{{Type: "text", Text: prompt}}
	}
	result, err := c.service.Run(ctx, owner, x.ID, input, emit, approve)
	if err == nil && ctx.Value(scheduledRunKey{}) != nil && channelTaskWait(result.Execution) {
		result, err = c.awaitScheduledTasks(ctx, owner, x, result, emit, approve)
	}
	mu.Lock()
	calls := toolCalls
	primaryText := answer.String()
	fallbackText := fallbackAnswer.String()
	mu.Unlock()
	out = c.finalizeUnattendedOutcome(ctx, out, result, err, primaryText, fallbackText, calls, &attachments)
	return out, result.Execution, err
}

func (c *Client) finalizeUnattendedOutcome(ctx context.Context, out automation.Outcome, result harness.RunResult, err error, primaryText, fallbackText string, toolCalls int, attachments *channelAttachments) automation.Outcome {
	if result.Execution != nil {
		out.RunID = result.Execution.RunID
		out.WaitForTasks = channelTaskWait(result.Execution)
	}
	out.ToolCalls = toolCalls
	if strings.TrimSpace(primaryText) != "" {
		out.Text = strings.ToValidUTF8(primaryText, "")
	} else if strings.TrimSpace(fallbackText) != "" {
		out.Text = strings.ToValidUTF8(fallbackText, "")
	}
	if attachments != nil {
		attachments.finish(&out)
	}
	out.Status = "needs_attention"
	if err == nil && result.StopReason == "end_turn" && (result.Execution == nil || result.Execution.Status == harness.ExecutionCompleted) {
		out.Status = "completed"
	} else if errors.Is(err, automation.ErrCancelled) || errors.Is(context.Cause(ctx), automation.ErrCancelled) {
		out.Status = "cancelled"
		out.AttentionReason = "cancelled"
	} else if result.Execution != nil && result.Execution.Status == harness.ExecutionWaitingInput {
		if len(result.Execution.WaitingInputs) > 0 {
			seen := map[string]bool{}
			tools := make([]string, 0, len(result.Execution.WaitingInputs))
			for _, w := range result.Execution.WaitingInputs {
				name := strings.TrimSpace(w.ToolName)
				if name != "" && !seen[name] {
					seen[name] = true
					tools = append(tools, name)
				}
			}
			if len(tools) > 0 {
				out.AttentionReason = "permission_required:" + strings.Join(tools, ",")
				if strings.TrimSpace(out.Text) == "" {
					out.Text = "等待权限确认（工具：" + strings.Join(tools, "、") + "）。可直接在定时任务收件箱中批准或拒绝，或打开执行会话处理。"
				}
			} else {
				out.AttentionReason = "permission_required"
			}
		} else if out.WaitForTasks || len(result.Execution.WaitingTasks) > 0 {
			out.AttentionReason = "waiting_tasks"
			if strings.TrimSpace(out.Text) == "" {
				out.Text = "任务已派发后台子任务但尚未在本次定时回合内结束，请打开执行会话查看子任务进度。"
			}
		} else if reason := strings.TrimSpace(result.Execution.BlockedReason); reason != "" {
			out.AttentionReason = "blocked:" + secrets.Mask(reason)
		}
	} else if err != nil {
		out.AttentionReason = "error:" + secrets.Mask(strings.TrimSpace(err.Error()))
	}
	if out.Status == "completed" && strings.TrimSpace(out.Text) == "" && out.RunID != "" && out.SessionID != "" {
		if reconstructed, rerr := c.channelRunAnswer(ctx, &automation.Outcome{SessionID: out.SessionID, RunID: out.RunID}); rerr == nil && reconstructed != nil {
			if strings.TrimSpace(reconstructed.Text) != "" {
				out.Text = reconstructed.Text
			}
			if len(out.Attachments) == 0 && len(reconstructed.Attachments) > 0 {
				out.Attachments = reconstructed.Attachments
			}
		}
	}
	if out.Status == "completed" && strings.TrimSpace(out.Text) == "" && len(out.Attachments) > 0 {
		names := make([]string, 0, len(out.Attachments))
		for _, a := range out.Attachments {
			if n := strings.TrimSpace(a.Name); n != "" {
				names = append(names, n)
			}
		}
		if len(names) > 0 {
			out.Text = fmt.Sprintf("已生成 %d 个附件：%s", len(names), strings.Join(names, "、"))
		}
	}
	return out
}

// awaitScheduledTasks converges background sub-tasks spawned during a scheduled
// run before the occurrence closes, reporting waiting_tasks progress while active.
func (c *Client) awaitScheduledTasks(ctx context.Context, owner string, x harness.Session, initial harness.RunResult, emit harness.EventHandler, approve harness.PermissionHandler) (harness.RunResult, error) {
	result := initial
	var watch interface {
		Wait(context.Context, time.Duration) error
		Close()
	}
	if c.service.Status != nil {
		w := c.service.Status.Subscribe(x.ID)
		defer w.Close()
		watch = w
	}
	for result.Execution != nil && channelTaskWait(result.Execution) {
		automation.ReportProgress(ctx, automation.LiveProgress{Phase: "waiting_tasks"})
		state, err := c.service.Execution(ctx, owner, x.ID, result.Execution.RunID)
		if err != nil {
			return result, err
		}
		result.Execution = &state
		if state.Status == harness.ExecutionCompleted {
			result.StopReason = "end_turn"
			return result, nil
		}
		if !channelTaskWait(&state) {
			return result, nil
		}
		continued, cerr := c.service.ContinueTaskWait(ctx, owner, state, harness.SessionUpdates{
			Events:     emit,
			Permission: approve,
		})
		if continued.Execution != nil {
			result = continued
		}
		if cerr == nil {
			if result.Execution != nil && result.Execution.Status == harness.ExecutionCompleted {
				result.StopReason = "end_turn"
				return result, nil
			}
			if !channelTaskWait(result.Execution) {
				return result, nil
			}
		} else if !errors.Is(cerr, harness.ErrExecutionWaitingInput) && !errors.Is(cerr, harness.ErrBusy) && !errors.Is(cerr, harness.ErrExecutionConflict) {
			return result, cerr
		}
		if watch != nil {
			if err := watch.Wait(ctx, 5*time.Second); err != nil {
				return result, err
			}
		} else {
			select {
			case <-ctx.Done():
				return result, ctx.Err()
			case <-time.After(500 * time.Millisecond):
			}
		}
	}
	return result, nil
}

func (c *Client) withChannelRunAdmission(ctx context.Context) context.Context {
	d, ok := channels.DispatchFromContext(ctx)
	if !ok || d.MessageID == "" || !c.channels.TracksTaskWaits(d.Instance) {
		return ctx
	}
	return hr.WithRunAdmission(hr.WithTransportCancellation(ctx), func(ctx context.Context, tx *sql.Tx, sessionID, runID string) error {
		return channels.BindRunTx(ctx, tx, d, sessionID, runID)
	})
}

func withScheduleRunAdmission(ctx context.Context, scheduleID, occurrenceID string) context.Context {
	return hr.WithRunAdmission(ctx, func(ctx context.Context, tx *sql.Tx, sessionID, runID string) error {
		return automation.BindOccurrenceRunTx(ctx, tx, scheduleID, occurrenceID, sessionID, runID)
	})
}

func skippedWaitingSchedule() automation.Outcome {
	return automation.Outcome{Status: "skipped", AttentionReason: "previous_run_waiting"}
}

func (c *Client) startAutomation(ctx context.Context, cfg Config) error {
	var err error
	c.scheduler, err = automation.New(ctx, c.store.DB(), func(ctx context.Context, spec automation.Spec, bind func(string) error) (automation.Outcome, error) {
		ctx = context.WithValue(ctx, scheduledRunKey{}, spec.ID)
		if spec.Source != nil {
			if err := c.authorizeScheduleSource(ctx, *spec.Source, true); err != nil {
				return automation.Outcome{}, err
			}
		}
		if spec.ReuseSession {
			// The very first run can be waiting without any completed session
			// to reuse. A skip owns neither that execution nor its approvals.
			var waiting bool
			if err := c.store.DB().QueryRowContext(ctx, `SELECT EXISTS(
SELECT 1 FROM harness_schedule_occurrences o JOIN harness_executions e ON e.session_id=o.session_id
WHERE o.schedule_id=? AND o.status IN ('needs_attention','unknown') AND (o.run_id=e.run_id OR o.run_id='')
AND e.status IN ('waiting_input','suspending','resuming'))`, spec.ID).Scan(&waiting); err != nil {
				return automation.Outcome{}, err
			}
			if waiting {
				return skippedWaitingSchedule(), nil
			}
		}
		return c.unattended(ctx, c.reusableScheduleSession(ctx, spec), spec.Workspace, spec.Prompt, spec.Approval, bind)
	})
	if err != nil {
		return err
	}
	c.channels, err = channels.New(ctx, c.store.DB(), c.channelRun)
	if err != nil {
		return err
	}
	c.channels.ResolveAttachment = c.channelAttachmentPath
	c.channels.Continue = c.continueChannelRun
	c.channels.ResolveBotTarget = c.resolveBotChannelTarget
	c.channels.BotBindingStatus = c.botChannelBindingStatus
	if err = c.channels.EnsureBundled(ctx); err != nil {
		return err
	}
	if err = c.channels.MigrateWeChat(ctx, channels.Config{Enabled: cfg.WeChat.Enabled, Workspace: cfg.WeChat.Workspace, LegacyAllowed: cfg.WeChat.AllowedUsers}); err != nil {
		return err
	}
	c.scheduleEvents = newScheduleEventBroker()
	c.scheduler.DefaultApproval = cfg.PermissionMode
	c.scheduler.NotifyTx = c.enqueueScheduleNotification
	c.scheduler.OnEvent = c.publishScheduleLifecycleEvent
	c.scheduler.Maintenance = c.pruneScheduleSources
	if c.service.Status != nil {
		if err = c.service.Status.EnableSchedules(ctx); err != nil {
			return err
		}
	}
	c.scheduler.Start(context.Background())
	c.channels.Start()
	return nil
}

func decodeManagement(request localhost.ManagementRequest, out any, keys ...string) error {
	allowed := map[string]bool{"operation": true}
	for _, key := range keys {
		allowed[key] = true
	}
	for key := range request.Fields {
		if !allowed[key] {
			return managementInvalid("unsupported field: " + key)
		}
	}
	fields := map[string]json.RawMessage{}
	for k, v := range request.Fields {
		if k != "operation" {
			fields[k] = v
		}
	}
	raw, _ := json.Marshal(fields)
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(out); err != nil {
		return managementInvalid("invalid management parameters")
	}
	return nil
}

func (c *Client) managementAutomation(ctx context.Context, r localhost.ManagementRequest) (any, error) {
	var in struct {
		ID              string            `json:"id"`
		IDs             []string          `json:"ids"`
		Bucket          string            `json:"bucket"`
		BeforeID        string            `json:"before_id"`
		Action          string            `json:"action"`
		Decision        string            `json:"decision"`
		IntentID        string            `json:"intent_id"`
		ExpectedVersion int64             `json:"expected_version"`
		Spec            automation.Spec   `json:"spec"`
		Paused          bool              `json:"paused"`
		Verify          string            `json:"verify_code"`
		Revision        int64             `json:"expected_revision"`
		Timing          automation.Timing `json:"timing"`
		Rearm           bool              `json:"rearm"`
		Patch           automation.Patch  `json:"patch"`
		AfterSequence   int64             `json:"after_sequence"`
		Limit           int               `json:"limit"`
	}
	var keys []string
	switch r.Operation {
	case "schedule.create":
		keys = []string{"spec"}
	case "schedule.pause":
		keys = []string{"id", "paused", "expected_revision"}
	case "schedule.delete":
		keys = []string{"id", "expected_revision"}
	case "schedule.reschedule":
		keys = []string{"id", "expected_revision", "timing", "rearm"}
	case "schedule.update":
		keys = []string{"id", "expected_revision", "patch"}
	case "schedule.run":
		keys = []string{"id", "expected_revision"}
	case "schedule.cancel":
		keys = []string{"id"}
	case "schedule.occurrence.events":
		keys = []string{"id", "after_sequence", "limit"}
	case "schedule.inbox":
		keys = []string{"limit"}
	case "schedule.history.page":
		keys = []string{"id", "bucket", "before_id", "limit"}
	case "schedule.history.delete":
		keys = []string{"ids"}
	case "schedule.triage":
		keys = []string{"ids", "action"}
	case "schedule.occurrence.approve":
		keys = []string{"id", "decision", "intent_id", "expected_version"}
	case "schedule.preview":
		keys = []string{"timing"}
	case "schedule.snapshot", "schedule.history", "schedule.ack", "wechat.review":
		keys = []string{"id"}
	case "wechat.login.poll":
		keys = []string{"id", "verify_code"}
	}
	if err := decodeManagement(r, &in, keys...); err != nil {
		return nil, err
	}
	switch r.Operation {
	case "schedule.create":
		if in.Spec.NotifyWeChat != "" && in.Spec.Notify == nil {
			// Older clients send notify_wechat; bind it to the live account now.
			in.Spec.Notify, in.Spec.NotifyWeChat = c.channels.LegacyTarget(in.Spec.NotifyWeChat), ""
		}
		if in.Spec.Notify != nil && in.Spec.Notify.Channel == desktopChannel {
			if in.Spec.Notify.Account == "" {
				in.Spec.Notify.Account = desktopAccount
			}
			if in.Spec.Notify.Sender == "" {
				in.Spec.Notify.Sender = desktopChannel
			}
		}
		if in.Spec.Notify != nil && !c.canNotifySchedule(in.Spec.Notify) {
			return nil, managementInvalid("notification requires a bound sender on an enabled channel")
		}
		workspace, err := session.NormalizeWorkspace(in.Spec.Workspace)
		if err != nil {
			return nil, managementInvalid("workspace does not exist or is invalid")
		}
		in.Spec.Workspace = workspace
		v, err := c.scheduler.Create(ctx, in.Spec)
		if err != nil {
			return nil, managementInvalid(err.Error())
		}
		return v, nil
	case "schedule.list":
		return c.scheduleList(ctx)
	case "schedule.snapshot":
		items, err := c.scheduleList(ctx)
		if err != nil {
			return nil, err
		}
		// Cards are bounded projections, not editable copies of task authority.
		// Keep even 200 maximum-sized prompts plus history below the IPC limit.
		for i := range items {
			items[i].Spec.Prompt = scheduleSummary(items[i].Spec.Prompt)
		}
		var history []automation.Occurrence
		if in.ID != "" {
			history, err = c.scheduleHistory(ctx, in.ID)
			if err != nil {
				return nil, err
			}
			for i := range history {
				history[i].Outcome.Text = scheduleSummary(history[i].Outcome.Text)
			}
		}
		inboxItems, inboxCounts, err := c.scheduleInbox(ctx, 100)
		if err != nil {
			return nil, err
		}
		for i := range inboxItems {
			inboxItems[i].Outcome.Text = scheduleSummary(inboxItems[i].Outcome.Text)
		}
		unread, _ := c.scheduler.UnreadCount(ctx)
		return map[string]any{"items": items, "status": c.scheduler.Status(), "history": history, "unread_count": unread, "inbox": inboxItems, "inbox_counts": inboxCounts}, nil
	case "schedule.inbox":
		inboxItems, inboxCounts, err := c.scheduleInbox(ctx, in.Limit)
		if err != nil {
			return nil, err
		}
		for i := range inboxItems {
			inboxItems[i].Outcome.Text = scheduleSummary(inboxItems[i].Outcome.Text)
		}
		unread, _ := c.scheduler.UnreadCount(ctx)
		return map[string]any{"items": inboxItems, "counts": inboxCounts, "unread_count": unread}, nil
	case "schedule.triage":
		updated, err := c.scheduler.SetTriage(ctx, in.IDs, in.Action)
		if err != nil {
			return nil, scheduleManagementError(err)
		}
		unread, _ := c.scheduler.UnreadCount(ctx)
		return map[string]any{"updated": updated, "unread_count": unread}, nil
	case "schedule.occurrence.approve":
		return c.scheduleOccurrenceApprove(ctx, in.ID, in.IntentID, in.Decision, in.ExpectedVersion)
	case "schedule.preview":
		v, err := in.Timing.Preview(time.Now())
		return v, scheduleManagementError(err)
	case "schedule.reschedule":
		v, err := c.scheduler.Reschedule(ctx, in.ID, in.Revision, in.Timing, in.Rearm)
		return v, scheduleManagementError(err)
	case "schedule.update":
		if in.Patch.Notify != nil && in.Patch.Notify.Channel == desktopChannel {
			if in.Patch.Notify.Account == "" {
				in.Patch.Notify.Account = desktopAccount
			}
			if in.Patch.Notify.Sender == "" {
				in.Patch.Notify.Sender = desktopChannel
			}
		}
		if in.Patch.Notify != nil && !c.canNotifySchedule(in.Patch.Notify) {
			return nil, managementInvalid("notification requires a bound sender on an enabled channel")
		}
		v, err := c.scheduler.Update(ctx, in.ID, in.Revision, in.Patch)
		return v, scheduleManagementError(err)
	case "schedule.run":
		v, err := c.scheduler.RunNow(ctx, in.ID, in.Revision)
		return v, scheduleManagementError(err)
	case "schedule.cancel":
		cancelled, err := c.scheduler.CancelRunning(ctx, in.ID)
		return map[string]any{"cancelled": cancelled, "id": in.ID}, scheduleManagementError(err)
	case "schedule.occurrence.events":
		return c.scheduleOccurrenceEvents(ctx, in.ID, in.AfterSequence, in.Limit)
	case "schedule.status":
		return c.scheduler.Status(), nil
	case "schedule.pause":
		if in.ID == "" || (string(r.Fields["paused"]) != "true" && string(r.Fields["paused"]) != "false") {
			return nil, managementInvalid("id and paused are required")
		}
		return map[string]any{"id": in.ID, "paused": in.Paused}, scheduleManagementError(c.scheduler.SetPaused(ctx, in.ID, in.Paused, in.Revision))
	case "schedule.history":
		return c.scheduleHistory(ctx, in.ID)
	case "schedule.history.page":
		items, more, err := c.scheduler.HistoryPage(ctx, in.ID, in.Bucket, in.BeforeID, in.Limit)
		if err != nil {
			return nil, scheduleManagementError(err)
		}
		if err := c.enrichScheduleOccurrences(ctx, items); err != nil {
			return nil, err
		}
		for i := range items {
			items[i].Outcome.Text = scheduleSummary(items[i].Outcome.Text)
		}
		return map[string]any{"items": items, "has_more": more}, nil
	case "schedule.history.delete":
		deleted, err := c.scheduler.DeleteHistory(ctx, in.IDs)
		if err != nil {
			return nil, scheduleManagementError(err)
		}
		return map[string]any{"deleted": deleted}, nil
	case "schedule.ack":
		return map[string]bool{"acknowledged": true}, c.scheduler.Acknowledge(ctx, in.ID)
	case "schedule.delete":
		return map[string]bool{"deleted": true}, scheduleManagementError(c.scheduler.Delete(ctx, in.ID, in.Revision))
	case "wechat.status":
		value, err := c.channels.Status(ctx, "wechat")
		if data, ok := value.(map[string]any); ok {
			data["bot_id"] = data["account"]
		}
		return value, channelManagementError(err)
	case "wechat.history":
		value, err := c.channels.History(ctx, "wechat")
		if rows, ok := value.([]any); ok {
			for _, row := range rows {
				if data, ok := row.(map[string]any); ok {
					data["bot_id"] = data["account"]
				}
			}
		}
		return value, err
	case "wechat.login.start":
		return c.channels.Login(ctx, "wechat", "login.start", "", "")
	case "wechat.login.poll":
		value, err := c.channels.Login(ctx, "wechat", "login.poll", in.ID, in.Verify)
		if data, ok := value.(map[string]any); ok {
			data["bot_id"], data["user_id"] = data["account"], data["owner"]
			data["status"] = data["state"]
			switch data["state"] {
			case "pending":
				data["status"] = "wait"
			case "scanned":
				data["status"] = "scaned"
			case "verification_required":
				data["status"] = "need_verifycode"
			case "binding_required":
				data["status"] = "confirmed"
			}
		}
		return value, channelManagementError(err)
	case "wechat.logout":
		return c.channels.Login(ctx, "wechat", "logout", "", "")
	case "wechat.review":
		return map[string]bool{"reviewed_without_replay": true}, c.channels.Review(ctx, "wechat", in.ID)
	default:
		return nil, managementInvalid("unsupported automation operation")
	}
}

// reusableScheduleSession continues the latest completed session of a
// ReuseSession task when it still exists in the task workspace.
func (c *Client) reusableScheduleSession(ctx context.Context, spec automation.Spec) string {
	previous := automation.PreviousSession(ctx)
	if !spec.ReuseSession || previous == "" {
		return ""
	}
	x, err := c.service.Store.Session(ctx, previous)
	if err != nil || !session.SameWorkspace(x.CWD, spec.Workspace) {
		return ""
	}
	return previous
}

// pruneScheduleSources drops provenance rows whose session or run is gone and
// outbox rows whose occurrence has left schedule history.
func (c *Client) pruneScheduleSources(ctx context.Context, _ time.Time) error {
	db := c.store.DB()
	if _, err := db.ExecContext(ctx, `DELETE FROM harness_schedule_sources WHERE session_id NOT IN (SELECT id FROM harness_sessions)`); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM harness_schedule_run_sources WHERE run_id NOT IN (SELECT id FROM harness_runs)`); err != nil {
		return err
	}
	return c.channels.PruneScheduleDeliveries(ctx)
}

func scheduleSummary(value string) string {
	text := []rune(value)
	if len(text) > 512 {
		return string(text[:512]) + "..."
	}
	return value
}

// ScheduleEventView is a bounded, read-only projection of one harness_events
// row for observing a running or completed schedule occurrence without taking
// a foreground Coordinator write lease.
type ScheduleEventView struct {
	Sequence  int64  `json:"sequence"`
	Kind      string `json:"kind"`
	AgentName string `json:"agent_name,omitempty"`
	Text      string `json:"text,omitempty"`
	ToolName  string `json:"tool_name,omitempty"`
	ToolID    string `json:"tool_call_id,omitempty"`
	Status    string `json:"status,omitempty"`
	Summary   string `json:"summary,omitempty"`
}

func (c *Client) scheduleOccurrenceEvents(ctx context.Context, occurrenceID string, afterSeq int64, limit int) (any, error) {
	if afterSeq < 0 {
		return nil, managementInvalid("after_sequence must be non-negative")
	}
	if limit <= 0 {
		limit = 100
	}
	if limit > 200 {
		limit = 200
	}
	occ, err := c.scheduler.GetOccurrence(ctx, occurrenceID)
	if err != nil {
		return nil, scheduleManagementError(err)
	}
	if err := c.scheduleNotifications(ctx, []*automation.Occurrence{&occ}); err != nil {
		return nil, err
	}
	if err := c.enrichOccurrenceApprovals(ctx, []*automation.Occurrence{&occ}); err != nil {
		return nil, err
	}
	events := []ScheduleEventView{}
	nextSeq := afterSeq
	hasMore := false
	if occ.Outcome.SessionID != "" && occ.Outcome.RunID != "" {
		rows, err := c.store.DB().QueryContext(ctx, `SELECT sequence,event FROM harness_events WHERE session_id=? AND run_id=? AND sequence>? ORDER BY sequence LIMIT ?`, occ.Outcome.SessionID, occ.Outcome.RunID, afterSeq, limit+1)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		scanned := 0
		for rows.Next() {
			var seq int64
			var raw []byte
			if err := rows.Scan(&seq, &raw); err != nil {
				return nil, err
			}
			scanned++
			if scanned > limit {
				hasMore = true
				break
			}
			nextSeq = seq
			var ev harness.RunEvent
			if json.Unmarshal(raw, &ev) != nil {
				continue
			}
			view, ok := projectScheduleEvent(seq, ev)
			if ok {
				events = append(events, view)
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return map[string]any{
		"occurrence":    occ,
		"events":        events,
		"next_sequence": nextSeq,
		"has_more":      hasMore,
	}, nil
}

func projectScheduleEvent(seq int64, ev harness.RunEvent) (ScheduleEventView, bool) {
	v := ScheduleEventView{
		Sequence:  seq,
		Kind:      ev.Kind,
		AgentName: ev.AgentName,
		ToolName:  ev.ToolName,
		ToolID:    ev.ToolCallID,
		Status:    ev.Status,
	}
	switch ev.Kind {
	case "text_delta", "reasoning_delta":
		if ev.Text == "" {
			return v, false
		}
		v.Text = boundScheduleText(secrets.Mask(ev.Text), 2048)
		return v, true
	case "tool_start":
		if len(ev.Arguments) > 0 {
			v.Summary = boundScheduleText(secrets.Mask(string(ev.Arguments)), 512)
		}
		return v, true
	case "tool_end":
		var parts []string
		for _, c := range ev.Content {
			if strings.TrimSpace(c.Text) != "" {
				parts = append(parts, c.Text)
			}
		}
		if len(parts) > 0 {
			v.Summary = boundScheduleText(secrets.Mask(strings.Join(parts, "\n")), 512)
		} else if ev.Text != "" {
			v.Summary = boundScheduleText(secrets.Mask(ev.Text), 512)
		}
		return v, true
	case "plan_update":
		var steps []string
		for _, p := range ev.Plan {
			if strings.TrimSpace(p.Content) != "" {
				steps = append(steps, fmt.Sprintf("[%s] %s", p.Status, p.Content))
			}
		}
		if len(steps) == 0 {
			return v, false
		}
		v.Summary = boundScheduleText(secrets.Mask(strings.Join(steps, "; ")), 512)
		return v, true
	case "budget_exhausted", "output_limit", "no_progress":
		v.Summary = boundScheduleText(secrets.Mask(ev.Text), 512)
		return v, true
	default:
		return v, false
	}
}

func boundScheduleText(value string, maxRunes int) string {
	value = strings.ToValidUTF8(value, "")
	runes := []rune(value)
	if len(runes) > maxRunes {
		return string(runes[:maxRunes]) + "..."
	}
	return value
}

func (c *Client) enrichOccurrenceApprovals(ctx context.Context, entries []*automation.Occurrence) error {
	if c == nil || c.store == nil {
		return nil
	}
	for _, occ := range entries {
		if occ == nil || occ.Outcome.Status != "needs_attention" || occ.Outcome.SessionID == "" {
			continue
		}
		occ.PendingApprovals, occ.ExecutionVersion = nil, 0
		if occ.Outcome.RunID == "" {
			// Pre-migration receipts and work stopped before admission cannot
			// establish ownership. The session remains available for review.
			occ.Outcome.AttentionReason = "unverified_execution"
			continue
		}
		rows, err := c.store.DB().QueryContext(ctx, `SELECT e.version,i.id,i.descriptor
FROM harness_executions e JOIN harness_execution_intents i ON i.run_id=e.run_id
WHERE e.session_id=? AND e.run_id=? AND e.status='waiting_input' AND i.state='pending' ORDER BY i.id`,
			occ.Outcome.SessionID, occ.Outcome.RunID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var raw []byte
			var id string
			var version int64
			var item harness.ExecutionInteraction
			if err := rows.Scan(&version, &id, &raw); err != nil {
				rows.Close()
				return err
			}
			if json.Unmarshal(raw, &item) == nil && item.ID == id {
				occ.PendingApprovals = append(occ.PendingApprovals, item)
				occ.ExecutionVersion = version
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
	}
	return nil
}

func (c *Client) scheduleOccurrenceApprove(ctx context.Context, occurrenceID, intentID, decision string, expectedVersion int64) (any, error) {
	if strings.TrimSpace(occurrenceID) == "" || strings.TrimSpace(intentID) == "" || expectedVersion < 1 {
		return nil, managementInvalid("occurrence id, intent_id and expected_version are required")
	}
	var permDecision harness.PermissionDecision
	switch decision {
	case string(harness.AllowOnce):
		permDecision = harness.AllowOnce
	case string(harness.RejectOnce):
		permDecision = harness.RejectOnce
	default:
		return nil, managementInvalid("decision must be allow_once or reject_once")
	}
	var runID string
	check := func(ctx context.Context, tx *sql.Tx, occ automation.Occurrence) error {
		if occ.Outcome.SessionID == "" || occ.Outcome.RunID == "" {
			return automation.ErrConflict
		}
		err := tx.QueryRowContext(ctx, `SELECT e.run_id FROM harness_executions e
JOIN harness_execution_intents i ON i.run_id=e.run_id
WHERE e.session_id=? AND e.run_id=? AND e.status='waiting_input' AND e.version=?
AND i.id=? AND i.state='pending'`, occ.Outcome.SessionID, occ.Outcome.RunID, expectedVersion, intentID).Scan(&runID)
		if errors.Is(err, sql.ErrNoRows) {
			return automation.ErrConflict
		}
		return err
	}
	err := c.scheduler.ResumeOccurrenceChecked(ctx, occurrenceID, check, func(runCtx context.Context, spec automation.Spec, resumedOcc automation.Occurrence) (automation.Outcome, error) {
		runCtx, cancel := context.WithTimeout(runCtx, 30*time.Minute)
		defer cancel()
		runCtx = context.WithValue(runCtx, scheduledRunKey{}, spec.ID)
		runCtx = withScheduleRunAdmission(runCtx, spec.ID, resumedOcc.ID)
		if spec.Source != nil {
			if err := c.authorizeScheduleSource(runCtx, *spec.Source, true); err != nil {
				return automation.Outcome{SessionID: resumedOcc.Outcome.SessionID}, err
			}
		}
		owner := hr.NewID()
		defer func() {
			_ = c.service.Disconnect(context.Background(), owner)
		}()
		x, err := c.service.Load(runCtx, owner, resumedOcc.Outcome.SessionID, spec.Workspace, false, nil)
		if err != nil {
			return automation.Outcome{SessionID: resumedOcc.Outcome.SessionID}, err
		}
		state, err := c.service.Execution(runCtx, owner, x.ID, runID)
		if err != nil {
			return automation.Outcome{SessionID: x.ID}, err
		}
		if state.Status != harness.ExecutionWaitingInput {
			return automation.Outcome{SessionID: x.ID}, automation.ErrConflict
		}
		if state.Version != expectedVersion {
			return automation.Outcome{SessionID: x.ID}, automation.ErrConflict
		}
		var mu sync.Mutex
		var answer strings.Builder
		var fallbackAnswer strings.Builder
		toolCalls := resumedOcc.Outcome.ToolCalls
		var lastPhase string
		attachments := channelAttachments{session: x.ID}
		emit := func(_ context.Context, e harness.RunEvent) error {
			attachments.observe(e)
			switch e.Kind {
			case "text_delta":
				mu.Lock()
				if e.AgentName == "" || e.AgentName == "deerflow" {
					if answer.Len() < 16000 {
						answer.WriteString(e.Text[:min(len(e.Text), 16000-answer.Len())])
					}
				} else if fallbackAnswer.Len() < 16000 {
					fallbackAnswer.WriteString(e.Text[:min(len(e.Text), 16000-fallbackAnswer.Len())])
				}
				changed := lastPhase != "responding"
				if changed {
					lastPhase = "responding"
				}
				calls := toolCalls
				mu.Unlock()
				if changed {
					automation.ReportProgress(runCtx, automation.LiveProgress{ToolCalls: calls, Phase: "responding"})
				}
			case "reasoning_delta":
				mu.Lock()
				changed := lastPhase != "thinking"
				if changed {
					lastPhase = "thinking"
				}
				calls := toolCalls
				mu.Unlock()
				if changed {
					automation.ReportProgress(runCtx, automation.LiveProgress{ToolCalls: calls, Phase: "thinking"})
				}
			case "tool_start":
				mu.Lock()
				toolCalls++
				lastPhase = "tool"
				calls := toolCalls
				mu.Unlock()
				automation.ReportProgress(runCtx, automation.LiveProgress{ToolCalls: calls, Phase: "tool", CurrentTool: e.ToolName})
			}
			if c.scheduleEvents != nil {
				if view, ok := projectScheduleEvent(e.Sequence, e); ok {
					c.publishLiveOccurrenceEvent(spec.ID, resumedOcc.ID, view)
				}
			}
			return nil
		}
		approve := func(_ context.Context, req harness.PermissionRequest) (harness.PermissionDecision, error) {
			if req.ID == intentID && req.SessionID == x.ID && req.RunID == runID {
				return permDecision, nil
			}
			return harness.PermissionCancelled, nil
		}
		result, err := c.service.ResumeExecution(runCtx, owner, x.ID, harness.ResumeExecutionRequest{
			RunID:           runID,
			ExpectedVersion: state.Version,
		}, emit, approve)
		if err == nil && channelTaskWait(result.Execution) {
			result, err = c.awaitScheduledTasks(runCtx, owner, x, result, emit, approve)
		}
		mu.Lock()
		calls := toolCalls
		primaryText := answer.String()
		fallbackText := fallbackAnswer.String()
		mu.Unlock()
		out := c.finalizeUnattendedOutcome(runCtx, automation.Outcome{SessionID: x.ID, RunID: runID}, result, err, primaryText, fallbackText, calls, &attachments)
		return out, err
	})
	if err != nil {
		return nil, scheduleManagementError(err)
	}
	return map[string]any{"resumed": true, "id": occurrenceID, "run_id": runID, "decision": decision}, nil
}

func scheduleManagementError(err error) error {
	if err == nil {
		return nil
	}
	code := "operation_failed"
	switch {
	case errors.Is(err, automation.ErrConflict):
		code = "conflict"
	case errors.Is(err, automation.ErrBusy):
		code = "busy"
	case errors.Is(err, automation.ErrNotFound):
		code = "not_found"
	case errors.Is(err, automation.ErrInvalid):
		code = "invalid_request"
	default:
		return err
	}
	return &localhost.ManagementError{Code: code, Message: err.Error()}
}

func (c *Client) setAutomationApproval(ctx context.Context, owner string, x harness.Session, approval string) error {
	scope := "task:" + x.ID
	var source automation.Source
	if scheduled, ok := ctx.Value(scheduledRunKey{}).(string); ok {
		scope = "schedule:" + scheduled
		source = automation.Source{Kind: "scheduled", Workspace: x.CWD}
	} else if d, ok := channels.DispatchFromContext(ctx); ok {
		var err error
		scope, err = c.channels.ApprovalScope(d)
		if err != nil {
			return err
		}
		source = c.channels.ScheduleSource(d, x.ID)
		if approval != harness.ApprovalFullAccess {
			source.Grant = ""
		}
	}
	if err := c.service.SetAutomationApproval(ctx, owner, x.ID, scope, approval, false); err != nil {
		return err
	}
	if source.Kind != "" {
		return c.bindScheduleSource(ctx, x.ID, source)
	}
	return nil
}

// Check at admission, resume, and again inside each tool dispatch. Reusing
// the original session must not preserve a revoked source grant.
func checkAutomationTx(ctx context.Context, tx *sql.Tx, x harness.Session) error {
	if id, ok := strings.CutPrefix(x.AutomationScope, "schedule:"); ok {
		var raw []byte
		if err := tx.QueryRowContext(ctx, "SELECT spec FROM harness_schedules WHERE id=?", id).Scan(&raw); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return harness.ErrPermissionDenied
			}
			return err
		}
		var spec automation.Spec
		if json.Unmarshal(raw, &spec) != nil || spec.ID != id || spec.Approval != x.ApprovalMode || !session.SameWorkspace(spec.Workspace, x.CWD) {
			return harness.ErrPermissionDenied
		}
		if spec.Source == nil || spec.Source.Kind == "desktop" {
			return nil
		}
		switch spec.Source.Kind {
		case "scheduled", "untrusted":
			return harness.ErrPermissionDenied
		case "buzz":
			return authorizeBuzzSchedule(ctx, tx, *spec.Source, true)
		default:
			return channels.CheckScheduleTx(ctx, tx, *spec.Source)
		}
	}
	if x.AutomationScope == "task:"+x.ID {
		return nil
	}
	return channels.CheckScopeTx(ctx, tx, x)
}
