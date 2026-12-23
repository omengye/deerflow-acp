package deerflow

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/channelproto"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/channels"
	"github.com/omengye/deerflow-acp/go-harness/internal/localhost"
	qrcode "github.com/skip2/go-qrcode"
)

func channelManagementError(err error) error {
	if errors.Is(err, channelproto.ErrAuthExpired) {
		return managementInvalid("Login expired; sign in again")
	}
	var public *channels.UserError
	if errors.As(err, &public) {
		return managementInvalid(public.Message)
	}
	return err
}

func (c *Client) managementChannel(ctx context.Context, r localhost.ManagementRequest) (any, error) {
	var in struct {
		ID              string            `json:"id"`
		Revision        int64             `json:"revision"`
		Workspace       string            `json:"workspace"`
		Options         map[string]string `json:"options"`
		Fields          map[string]string `json:"fields"`
		Enabled         bool              `json:"enabled"`
		Login           string            `json:"login_id"`
		Verify          string            `json:"verify_code"`
		Message         string            `json:"message_id"`
		Session         string            `json:"session_id"`
		Account         string            `json:"account"`
		Before          int64             `json:"before"`
		Manifest        channels.Manifest `json:"manifest"`
		Approval        string            `json:"approval"`
		ReadOnly        *bool             `json:"read_only"`
		RestrictionOnly bool              `json:"restriction_only"`
	}
	keys := []string{"id"}
	switch r.Operation {
	case "channel.list":
		keys = nil
	case "channel.install":
		keys = append(keys, "manifest")
	case "channel.update":
		keys = append(keys, "manifest", "revision")
	case "channel.rollback":
		keys = append(keys, "revision")
	case "channel.configure":
		keys = append(keys, "revision", "workspace", "options", "enabled")
	case "channel.permissions":
		keys = append(keys, "revision", "approval", "read_only", "restriction_only")
	case "channel.login.poll":
		keys = append(keys, "login_id", "verify_code")
	case "channel.login.start":
		keys = append(keys, "fields")
	case "channel.review":
		keys = append(keys, "message_id", "account")
	case "channel.history":
		keys = append(keys, "session_id", "account", "before")
	case "channel.session.delete":
		keys = append(keys, "account", "session_id")
	}
	if err := decodeManagement(r, &in, keys...); err != nil {
		return nil, err
	}
	switch r.Operation {
	case "channel.list":
		return c.channels.List(ctx)
	case "channel.status":
		return c.channels.Status(ctx, in.ID)
	case "channel.install":
		return c.channels.Install(ctx, in.ID, in.Manifest)
	case "channel.update":
		return c.channels.Update(ctx, in.ID, in.Revision, in.Manifest, false)
	case "channel.rollback":
		return c.channels.Update(ctx, in.ID, in.Revision, channels.Manifest{}, true)
	case "channel.configure":
		return c.channels.Configure(ctx, in.ID, in.Revision, in.Workspace, in.Options, in.Enabled)
	case "channel.permissions":
		v, err := c.channels.UpdatePermissions(ctx, in.ID, in.Revision, channels.PermissionUpdate{Approval: in.Approval, ReadOnly: in.ReadOnly, RestrictionOnly: in.RestrictionOnly})
		return v, channelManagementError(err)
	case "channel.pair.refresh":
		return c.channels.RefreshPair(ctx, in.ID)
	case "channel.history":
		_, scoped := r.Fields["session_id"]
		_, account := r.Fields["account"]
		_, paged := r.Fields["before"]
		if scoped != account || paged && !scoped || in.Before < 0 {
			return nil, managementInvalid("invalid channel history scope")
		}
		if scoped {
			return c.channels.SessionMessages(ctx, in.ID, in.Account, in.Session, in.Before)
		}
		return c.channels.History(ctx, in.ID)
	case "channel.sessions":
		return c.channels.Sessions(ctx, in.ID)
	case "channel.session.delete":
		release, err := c.service.DeleteChannelSession(ctx, in.ID, in.Account, in.Session)
		switch {
		case errors.Is(err, harness.ErrBusy), errors.Is(err, harness.ErrAttachedElsewhere):
			return nil, &localhost.ManagementError{Code: "busy", Message: "请先关闭已打开的任务，或等待任务与消息投递完成后再删除。"}
		case errors.Is(err, harness.ErrReceiptConflict):
			return nil, &localhost.ManagementError{Code: "unresolved_receipts", Message: "请先核对结果未知的投递或工具操作，再删除会话。"}
		case errors.Is(err, harness.ErrNotFound), errors.Is(err, harness.ErrInvalidInput):
			return nil, managementInvalid("无法删除指定的渠道会话，请刷新后重试。")
		case err != nil:
			return nil, err
		}
		return map[string]bool{"release_local": release}, nil
	case "channel.review":
		if _, scoped := r.Fields["account"]; scoped {
			return map[string]bool{"reviewed_without_replay": true}, c.channels.ReviewMessage(ctx, in.ID, in.Account, in.Message)
		}
		return map[string]bool{"reviewed_without_replay": true}, c.channels.Review(ctx, in.ID, in.Message)
	case "channel.login.start", "channel.login.poll", "channel.login.cancel", "channel.logout":
		value, err := c.channels.LoginWithFields(ctx, in.ID, strings.TrimPrefix(r.Operation, "channel."), in.Login, in.Verify, in.Fields)
		if err != nil {
			return nil, err
		}
		data, ok := value.(map[string]any)
		if !ok {
			return value, nil
		}
		if content, _ := data["qrcode_content"].(string); content != "" {
			png, e := qrcode.Encode(content, qrcode.Medium, 320)
			if e != nil {
				return nil, e
			}
			data["qr_png"] = base64.StdEncoding.EncodeToString(png)
		}
		return data, nil
	default:
		return nil, managementInvalid("unsupported channel operation")
	}
}
