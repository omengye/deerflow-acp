package channels

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/channelproto"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/session"
)

type asyncDispatchKey struct{}
type activeDispatch struct {
	account, conversation, sender, workspace string
	messageID, waitSession                   string
	cancel                                   context.CancelFunc
	stop                                     context.CancelFunc
	done                                     chan struct{}
}

func newActiveDispatch(parent context.Context, auth channelproto.Auth, cfg Config, msg channelproto.Message) (context.Context, *activeDispatch) {
	ctx, cancel := context.WithCancelCause(parent)
	return ctx, &activeDispatch{account: auth.Account, conversation: msg.Conversation, sender: msg.Sender, workspace: cfg.Workspace, messageID: msg.ID,
		cancel: func() { cancel(context.Canceled) }, stop: func() { cancel(session.ErrExplicitCancel) }, done: make(chan struct{})}
}

func (a *activeDispatch) matches(auth channelproto.Auth, cfg Config, msg channelproto.Message) bool {
	return a.account == auth.Account && a.conversation == msg.Conversation && a.sender == msg.Sender && a.workspace == cfg.Workspace
}
func (m *Manager) workerStep(ctx context.Context, i *instance) error {
	i.mu.Lock()
	if i.active != nil {
		select {
		case <-i.active.done:
			i.active = nil
		default:
		}
	}
	i.mu.Unlock()
	return m.step(context.WithValue(ctx, asyncDispatchKey{}, true), i)
}
func (m *Manager) joinActive(i *instance) {
	i.mu.Lock()
	a := i.active
	if a != nil {
		a.cancel()
	}
	i.mu.Unlock()
	if a != nil {
		<-a.done
	}
	i.mu.Lock()
	i.active = nil
	i.mu.Unlock()
}

func (i *instance) commandReviewHint() string {
	switch {
	case !i.supportsCommandReview():
		return ""
	case i.commandReviewEnabled():
		return "\n单次命令审批已开启。待审批消息会自动附上 /approve 确认码 和 /deny 确认码，10 分钟内有效。可用 /review 编号 查看可展示的完整命令，原文隐藏时请在桌面核对。发送 /status 可查看当前确认码。"
	case len(i.cfg.LegacyAllowed) != 0:
		return "\n当前绑定不允许在私聊中审批命令，请在桌面检查渠道权限。"
	default:
		return "\n单次命令审批未开启。可在桌面「设置 → 渠道」为当前绑定开启。"
	}
}

func (m *Manager) control(ctx context.Context, i *instance, auth channelproto.Auth, cfg Config, msg channelproto.Message, session string) error {
	command := strings.TrimSpace(msg.Text)
	reply := ""
	var confirmationCode string
	var dropped int64
	i.mu.Lock()
	if i.auth.Account != auth.Account || i.auth.Owner != auth.Owner || i.cfg.Workspace != cfg.Workspace {
		i.mu.Unlock()
		return userError("channel identity changed")
	}
	active := i.active
	if active != nil {
		select {
		case <-active.done:
			active = nil
		default:
		}
	}
	policy := effectiveApproval(i.cfg, i.auth)
	if d, ok := DispatchFromContext(ctx); !ok || d.Revision != i.revision {
		i.mu.Unlock()
		return userError("channel policy changed")
	}
	if command == "/stop" {
		// A quick run can finish before /stop arrives. Cancel earlier queued
		// prompts even then, while preserving controls and newer messages.
		result, err := m.db.ExecContext(ctx, `UPDATE harness_channel_messages SET status='ignored' WHERE instance=? AND account=? AND conversation=? AND sender=? AND workspace=? AND status='queued' AND rowid<(SELECT rowid FROM harness_channel_messages WHERE instance=? AND account=? AND id=?) AND NOT (trim(text) IN ('/status','/stop','/help','/permission') OR trim(text) LIKE '/permission %')`, i.id, auth.Account, msg.Conversation, msg.Sender, cfg.Workspace, i.id, auth.Account, msg.ID)
		if err != nil {
			i.mu.Unlock()
			return err
		}
		dropped, err = result.RowsAffected()
		if err != nil {
			i.mu.Unlock()
			return err
		}
	}
	switch {
	case command == "/help":
		reply = "/new 新会话\n/status 查看任务和待审批调用\n/permission 查看权限，用 /permission ask 或 /permission auto 切换模式\n/permission full 需先在桌面授权，仍受本机工具限制\n/resume 从原断点继续\n/approve 确认码 或 /deny 确认码 逐项决定。仅在提示允许的非命令调用中可省略确认码\n/stop 停止当前任务" + i.commandReviewHint()
	case command == "/permission":
		reply = "当前权限：" + ApprovalLabel(policy) + "。用 /permission ask 或 /permission auto 切换模式。/permission full 需先在桌面授权。" + i.commandReviewHint()
	case strings.HasPrefix(command, "/permission "):
		mode := strings.TrimSpace(strings.TrimPrefix(command, "/permission "))
		if mode == "full" {
			mode = harness.ApprovalFullAccess
		}
		if active != nil {
			reply = "任务正在运行，先发送 /stop 并等待结束，再修改权限。"
		} else if err := m.setPermissionsLocked(ctx, i, PermissionUpdate{Approval: mode}, false, i.id, msg.ID); err != nil {
			var public *UserError
			if errors.As(err, &public) {
				reply = public.Message
			} else {
				i.mu.Unlock()
				return err
			}
		} else {
			i.mu.Unlock()
			return nil
		}
	case active != nil && active.matches(auth, cfg, msg) && (active.waitSession == "" || active.waitSession == session) && command == "/stop":
		if i.manifest.supportsTaskMessages() && active.messageID != "" {
			// A stop can land while the worker is only inspecting dependencies.
			// Fence the idle wait as well as cancelling any in-flight attempt.
			_, err := m.db.ExecContext(ctx, `UPDATE harness_channel_runs SET stop_requested=1,next_check_ms=0 WHERE instance=? AND account=? AND id=?`, i.id, auth.Account, active.messageID)
			if err != nil {
				i.mu.Unlock()
				return err
			}
		}
		if active.stop != nil {
			active.stop()
		} else {
			active.cancel()
		}
		reply = "已请求停止当前任务，正在等待工具清理完成。已取消排队的问题；已产生的效果不会自动撤销。"
	case active != nil && active.waitSession != "" && active.waitSession == session && active.matches(auth, cfg, msg) && command == "/status":
		reply = "当前权限：" + ApprovalLabel(policy) + "\n正在处理后台任务的结果。\n会话：" + session
	case active != nil && active.waitSession == "" && active.matches(auth, cfg, msg) && command == "/status":
		reply = "当前权限：" + ApprovalLabel(policy) + "\n任务正在运行。发送 /stop 可请求停止。\n会话：" + session
	}
	i.mu.Unlock()
	if reply == "" {
		runWorkspace := cfg.Workspace
		runPolicy := policy
		if botTarget, ok := BotBridgeFromContext(ctx); ok {
			if botTarget.Workspace != "" {
				runWorkspace = botTarget.Workspace
			}
			if botTarget.Approval != "" {
				runPolicy = harness.LimitApproval(runPolicy, botTarget.Approval)
			}
		}
		out, err := m.run(ctx, session, runWorkspace, command, runPolicy, func(string) error { return nil })
		reply = out.Text
		confirmationCode = out.ConfirmationCode
		if out.Attention != "" {
			reply = attentionReply(out.Attention, reply)
		}
		if err != nil && reply == "" {
			reply = "暂时无法读取或操作该任务，请稍后重试 /status。"
		}
		if dropped > 0 {
			reply = "已取消排队的问题。\n" + reply
		}
	}
	persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	_, err := m.db.ExecContext(persist, `UPDATE harness_channel_messages SET status='ready',reply=?,session_id=?,offered_confirmation=? WHERE instance=? AND account=? AND id=? AND status='running'`, boundedText(reply), session, confirmationCode, i.id, auth.Account, msg.ID)
	return err
}
