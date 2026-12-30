package deerflow

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/channelproto"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/automation"
	"github.com/omengye/deerflow-acp/go-harness/internal/channels"
	hr "github.com/omengye/deerflow-acp/go-harness/internal/runtime"
)

// Channel commands never reach the model or change an old execution's approvals.
func (c *Client) channelRun(ctx context.Context, existing, workspace, prompt, approval string, bind func(string) error) (out automation.Outcome, err error) {
	if len(channels.InboundContentFromContext(ctx)) == 0 {
		command := strings.Fields(strings.TrimSpace(prompt))
		if len(command) > 0 {
			switch command[0] {
			case "/status", "/resume", "/review", "/approve", "/deny", "/stop":
				return c.channelExecutionCommand(ctx, existing, workspace, command, approval)
			}
		}
		if strings.TrimSpace(prompt) == "/new" {
			ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			if botTarget, botBridged := channels.BotBridgeFromContext(ctx); botBridged {
				if !botTarget.AllowNewTopic {
					return automation.Outcome{SessionID: existing, Status: "completed", Text: "当前渠道绑定不允许在聊天中开启 Bot 新话题，请在桌面端 Bot 中开启。"}, nil
				}
				home, homeErr := c.service.Store.PersonalHome(ctx)
				if homeErr != nil {
					return out, homeErr
				}
				next, topicErr := c.service.NewPersonalTopic(ctx, workspace, approval, home.Revision)
				if topicErr != nil {
					return out, topicErr
				}
				if err = bind(next.MainSessionID); err != nil {
					return out, err
				}
				c.service.NotifySessionChanged(next.MainSessionID)
				return automation.Outcome{SessionID: next.MainSessionID, Status: "completed", Text: "已为 Bot 开启并切换到新话题。请发送你的问题。\n话题：" + next.MainSessionID + "\n旧话题和待审批记录仍保留在 Bot 历史中。"}, nil
			}
			owner := hr.NewID()
			defer func() { err = errors.Join(err, c.service.Disconnect(context.Background(), owner)) }()
			x, err := c.service.NewSession(ctx, owner, workspace)
			if err != nil {
				return out, err
			}
			if err = c.setAutomationApproval(ctx, owner, x, approval); err != nil {
				return out, err
			}
			// Binding and the command's session receipt commit together in the inbox.
			if err = bind(x.ID); err != nil {
				return out, err
			}
			return automation.Outcome{SessionID: x.ID, Status: "completed", Text: "已创建并切换到新会话。请发送你的问题。\n会话：" + x.ID + "\n旧会话和记录仍保留，待审批任务不会自动批准或重试。"}, nil
		}
	}
	var tools channelTools
	out, execution, err := c.unattendedWithEvents(ctx, existing, workspace, prompt, approval, bind, tools.observe)
	if out.SessionID == "" {
		out.SessionID = existing
	}
	if err != nil || out.Status != "completed" {
		if _, botBridged := channels.BotBridgeFromContext(ctx); botBridged && errors.Is(err, harness.ErrBusy) {
			out.Attention = "桌面端正在处理当前 Bot 话题，请稍后再试，或发送 /status 查看状态。"
		} else {
			out.Attention = channelAttention(out.SessionID, execution, err)
		}
		if execution != nil && execution.Status == harness.ExecutionWaitingInput {
			if _, ok := channels.DispatchFromContext(ctx); ok {
				status, statusErr := c.channelExecutionCommand(ctx, out.SessionID, workspace, []string{"/status"}, approval)
				if statusErr == nil {
					out.Attention = status.Text
					out.ConfirmationCode = status.ConfirmationCode
					if out.RunID == "" {
						out.Attention += "\n这条新问题尚未执行。原任务结束后可以重新发送。"
					}
				}
			}
		}
	}
	out.Text = tools.finish(ctx, execution, out.Text)
	return out, err
}

type channelTool struct{ id, name, status string }
type channelTools struct {
	mu      sync.Mutex
	items   []channelTool
	omitted bool
}

func (t *channelTools) observe(ctx context.Context, e harness.RunEvent) error {
	if e.Kind != "tool_start" && e.Kind != "tool_execute" && e.Kind != "tool_end" {
		return nil
	}
	phase := "start"
	if e.Kind == "tool_end" {
		phase = "end"
	}
	channels.PublishToolProgress(ctx, channelproto.ToolProgress{
		RunID: e.RunID, ToolCallID: e.ToolCallID, ToolName: channelToolDescription(e.ToolName), Phase: phase, Status: e.Status,
	})
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := range t.items {
		if t.items[i].id == e.ToolCallID {
			t.items[i].status = e.Status
			return nil
		}
	}
	if len(t.items) == 8 {
		t.items = t.items[1:]
		t.omitted = true
	}
	t.items = append(t.items, channelTool{e.ToolCallID, e.ToolName, e.Status})
	return nil
}

func (t *channelTools) finish(ctx context.Context, state *harness.ExecutionState, answer string) string {
	if state != nil {
		for _, pending := range state.WaitingInputs {
			// Model prose can repeat private arguments or imitate approval
			// commands. Keep the notice and tool summary host-authored.
			if channels.IsCommandTool(pending.ToolName) {
				answer = ""
			}
			channels.PublishToolProgress(ctx, channelproto.ToolProgress{
				RunID: state.RunID, ToolCallID: pending.ToolCallID, ToolName: channelToolDescription(pending.ToolName), Phase: "end", Status: "blocked",
			})
		}
	}
	if channels.FinishFeedback(ctx) {
		return answer
	}
	summary := t.summary(state)
	if summary == "" || answer == "" {
		return summary + answer
	}
	return summary + "\n\n" + answer
}

func (t *channelTools) summary(state *harness.ExecutionState) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.items) == 0 {
		return ""
	}
	lines := []string{"工具调用摘要"}
	if t.omitted {
		lines = append(lines, "（仅显示最近 8 项，完整记录见桌面端）")
	}
	for _, item := range t.items {
		status := "未完成，请查看桌面端"
		switch item.status {
		case "completed":
			status = "已完成"
		case "failed":
			status = "未成功"
		}
		if state != nil {
			for _, pending := range state.WaitingInputs {
				if pending.ToolCallID == item.id {
					status = "等待确认"
				}
			}
		}
		lines = append(lines, "- "+channelToolDescription(item.name)+"："+status)
	}
	return strings.Join(lines, "\n")
}

// Only host-authored labels are exported. Never forward arguments, tool output,
// descriptions, URLs, commands or raw errors; these can contain credentials.
func channelToolDescription(name string) string {
	labels := map[string]string{
		"skill": "加载 Skill", "skill_inspect": "检查 Skill 信息",
		"read_skill_file": "读取 Skill 文件", "list_skill_files": "列出 Skill 文件",
		"list_directory": "列出目录", "read_file": "读取文件",
		"read_tool_output": "读取工具输出", "execute": "执行终端命令",
		"write_file": "写入文件", "edit_file": "编辑文件",
		"present_files":    "提交结果文件",
		"list_attachments": "列出附件", "read_attachment": "读取附件",
		"analyze_attachment": "分析表格附件", "save_session_image": "保存会话图片",
		"web_fetch": "访问网页或网络接口", "web_search": "搜索网页",
		"bash": "执行终端命令", "shell": "执行终端命令", "execute_command": "执行终端命令",
		"ask_clarification": "请求补充信息", "task": "执行子任务",
		"skill_edit":    "修改已安装的 Skill",
		"schedule_read": "查询定时任务", "schedule_manage": "管理定时任务",
		"secret_read": "查询密钥", "secret_manage": "管理密钥",
	}
	if label, ok := labels[name]; ok {
		return name + "（" + label + "）"
	}
	return "扩展工具（名称和参数请在桌面端查看）"
}

func channelAttention(session string, state *harness.ExecutionState, err error) string {
	if errors.Is(err, harness.ErrModelVisionUnavailable) {
		return "当前模型未开启图片输入，无法识别发送的图片。\n请在桌面「设置 → 模型设置」为当前模型开启「支持图片输入」，或切换到支持视觉的模型后重新发送。\n会话：" + session
	}
	if errors.Is(err, harness.ErrModelAudioUnavailable) {
		return "当前模型未开启音频输入，无法直接识别这段语音。\n请在桌面「设置 → 模型设置」为当前模型开启「支持音频输入」，或切换到支持音频的模型后重新发送。\n会话：" + session
	}
	// A provider outage can exhaust the engine's bounded retries and leave a
	// terminal run with no checkpoint. Forward only the host classification.
	var persistence interface{ PersistenceFailure() bool }
	if state != nil && state.Status == harness.ExecutionFailed && (state.BlockedReason == "" || state.BlockedReason == harness.ErrExecutionCheckpointMissing.Error()) &&
		errors.Is(err, harness.ErrModelUnavailable) && !(errors.As(err, &persistence) && persistence.PersistenceFailure()) {
		return "模型服务暂时不可用，本次执行已结束。如果任务涉及工具操作，请先核对已完成的步骤。稍后可在当前聊天重新发送仍需处理的问题。\n会话：" + session
	}
	lines := []string{"任务尚未完成，需要在桌面端检查或恢复。"}
	if state != nil && state.Status == harness.ExecutionWaitingInput {
		lines[0] = "当前会话有待确认的任务，尚未完成。"
		for i, pending := range state.WaitingInputs {
			if i == 8 {
				lines = append(lines, "更多待确认工具请在桌面端查看。")
				break
			}
			lines = append(lines, "待确认工具："+channelToolDescription(pending.ToolName))
		}
		if len(state.WaitingInputs) > 0 {
			lines = append(lines, "当前权限策略要求在桌面端确认这些调用。")
		}
		if !state.Resumable {
			lines = append(lines, "此任务目前不能直接恢复，请先在桌面端检查。")
		}
	} else if errors.Is(err, harness.ErrAttachedElsewhere) || errors.Is(err, harness.ErrBusy) {
		lines[0] = "当前会话正被桌面端或其他执行占用，本条消息未开始执行。"
	}
	lines = append(lines, "会话："+session, "请在设置 > 渠道中选择当前渠道，进入最近会话并打开任务。", "处理后请在当前聊天重新发送未执行的问题，也可发送 /new 切换到新会话。旧任务和记录会保留，本条消息不会自动重试。")
	return strings.Join(lines, "\n")
}
