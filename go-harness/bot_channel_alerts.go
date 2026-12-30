package deerflow

import (
	"context"
	"fmt"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/internal/channels"
	hr "github.com/omengye/deerflow-acp/go-harness/internal/runtime"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
)

func (c *Client) resolveBotChannelTarget(ctx context.Context, instance, account, sender string) (channels.BotTarget, error) {
	binding, ok, err := c.service.Store.BotChannelBindingFor(ctx, instance, account, sender)
	if err != nil || !ok || !binding.Enabled {
		return channels.BotTarget{}, err
	}
	home, err := c.service.Store.PersonalHome(ctx)
	if err != nil {
		return channels.BotTarget{}, err
	}
	target := channels.BotTarget{
		Bound:         true,
		AllowNewTopic: binding.AllowNewTopic,
	}
	if home.State == "ready" && home.MainSessionID != "" {
		target.SessionID = home.MainSessionID
		if home.Session != nil {
			target.Workspace = home.Session.CWD
			target.Approval = home.Session.ApprovalMode
		}
	}
	return target, nil
}

func (c *Client) botChannelBindingStatus(ctx context.Context, instance, account, owner string) map[string]any {
	binding, ok, err := c.service.Store.BotChannelBindingFor(ctx, instance, account, owner)
	if err != nil || !ok {
		return map[string]any{"bound": false}
	}
	return map[string]any{
		"bound":           binding.Enabled,
		"push_approvals":  binding.PushApprovals,
		"push_failures":   binding.PushFailures,
		"allow_new_topic": binding.AllowNewTopic,
		"updated_at":      binding.UpdatedAt,
	}
}

// NotifyBotChannelAlert enqueues an idempotent outbound alert to any paired
// channel bound to the Bot home when a Bot topic needs approval or fails.
func (c *Client) NotifyBotChannelAlert(ctx context.Context, kind, sessionID, targetID string, version int64, summary string) (int, error) {
	if c.channels == nil || sessionID == "" || targetID == "" {
		return 0, nil
	}
	if kind != "approval" && kind != "failure" {
		return 0, nil
	}
	home, err := c.service.Store.PersonalHome(ctx)
	if err != nil || home.MainSessionID == "" {
		return 0, err
	}
	belongs := home.MainSessionID == sessionID
	if !belongs {
		for _, past := range home.PastSessions {
			if past.SessionID == sessionID {
				belongs = true
				break
			}
		}
	}
	if !belongs {
		return 0, nil
	}
	bindings, err := c.service.Store.ListBotChannelBindings(ctx)
	if err != nil || len(bindings) == 0 {
		return 0, err
	}
	summary = strings.TrimSpace(secrets.Mask(summary))
	var text string
	if kind == "approval" {
		text = "【Bot 待确认】有一项操作需要你确认。请回到桌面端核对，或发送 /status 查看状态。"
		if summary != "" {
			text = fmt.Sprintf("【Bot 待确认】%s\n请回到桌面端核对，或发送 /status 查看状态。", summary)
		}
	} else {
		text = "【Bot 任务异常】有一项后台任务执行失败，请回到桌面端查看详情。"
		if summary != "" {
			text = fmt.Sprintf("【Bot 任务异常】%s\n请回到桌面端查看详情。", summary)
		}
	}
	dedupeID := fmt.Sprintf("bot-alert-%s-%s-%d", kind, targetID, version)
	sent := 0
	for _, b := range bindings {
		if !b.Enabled {
			continue
		}
		if kind == "approval" && !b.PushApprovals {
			continue
		}
		if kind == "failure" && !b.PushFailures {
			continue
		}
		ok, err := c.channels.EnqueueBotAlert(ctx, b.Instance, b.Account, b.Sender, dedupeID, sessionID, text)
		if err != nil {
			return sent, err
		}
		if ok {
			sent++
		}
	}
	return sent, nil
}

func (c *Client) bindBotChannel(ctx context.Context, instance string, pushApprovals, pushFailures, allowNewTopic bool, expectedRev int64) (hr.BotChannelBinding, error) {
	if c.channels == nil {
		return hr.BotChannelBinding{}, managementInvalid("channels are not enabled")
	}
	account, owner, _, ok := c.channels.PairedIdentity(instance)
	if !ok {
		return hr.BotChannelBinding{}, managementInvalid("channel must be authenticated and paired with an owner before binding to Bot")
	}
	return c.service.Store.UpsertBotChannelBinding(ctx, hr.BotChannelBinding{
		Instance:      instance,
		Account:       account,
		Sender:        owner,
		Enabled:       true,
		PushApprovals: pushApprovals,
		PushFailures:  pushFailures,
		AllowNewTopic: allowNewTopic,
	}, expectedRev)
}

// resolveBotPastApprovalTarget lets a Bot-bound channel user resolve or inspect
// a pending approval on a visible past Bot topic after switching to a new topic.
func (c *Client) resolveBotPastApprovalTarget(ctx context.Context, currentID string, command []string, deciding bool) (sessionID, cwd string, ok bool) {
	home, err := c.service.Store.PersonalHome(ctx)
	if err != nil || len(home.PastSessions) == 0 {
		return "", "", false
	}
	db := c.store.DB()
	hasWaiting := func(sid string) bool {
		if sid == "" {
			return false
		}
		var waiting bool
		_ = db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM harness_executions WHERE session_id=? AND status='waiting_input')`, sid).Scan(&waiting)
		return waiting
	}
	pastByID := make(map[string]string, len(home.PastSessions))
	for _, p := range home.PastSessions {
		if p.Session != nil && p.Session.CWD != "" {
			pastByID[p.SessionID] = p.Session.CWD
		}
	}
	// If an explicit confirmation code was provided, route directly to the
	// confirmed session when it belongs to visible Bot history.
	if deciding && len(command) == 2 && strings.TrimSpace(command[1]) != "" {
		var targetSession string
		if err := db.QueryRowContext(ctx, `SELECT session_id FROM harness_channel_confirmations WHERE code=? AND used=0`, strings.TrimSpace(command[1])).Scan(&targetSession); err == nil {
			if targetSession != currentID {
				if pastCWD, found := pastByID[targetSession]; found {
					return targetSession, pastCWD, true
				}
			}
		}
	}
	if hasWaiting(currentID) {
		return "", "", false
	}
	for _, p := range home.PastSessions {
		if pastCWD, found := pastByID[p.SessionID]; found && hasWaiting(p.SessionID) {
			return p.SessionID, pastCWD, true
		}
	}
	return "", "", false
}
