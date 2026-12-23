package channels

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/channelproto"
	"github.com/omengye/deerflow-acp/go-harness/harness"
)

// NativeImage keeps generated images and supported image artifacts on the
// image transport. Other explicitly published artifacts travel as files.
func NativeImage(ref harness.AssetRef) bool {
	return ref.Kind == harness.AssetImage || channelproto.ImageMIME(ref.MimeType)
}

const assetURI = `deerflow-asset://[A-Za-z0-9_-]+/[A-Za-z0-9_-]+`

var assetLink = regexp.MustCompile(`!?\[[^\]\r\n]*\]\(<?` + assetURI + `>?\)|<?` + assetURI + `>?`)

// Format desktop-only links for chat. Matching a URI never authorizes a send.
func attachmentText(text string, refs []harness.AssetRef) string {
	if !strings.Contains(text, "deerflow-asset://") {
		return text
	}
	return assetLink.ReplaceAllStringFunc(text, func(link string) string {
		uri := strings.TrimRight(link[strings.LastIndex(link, "deerflow-asset://"):], ">)")
		for _, ref := range refs {
			if uri == harness.AssetURI(ref) {
				if channelproto.ValidFileName(ref.Name) {
					return "附件「" + ref.Name + "」"
				}
				return "（见附件）"
			}
		}
		return "（请在桌面会话查看该文件）"
	})
}

// Keep the original table and image keys so queued images and their receipts
// survive upgrades. Each row already carries a complete typed asset reference.
func saveAttachmentsTx(ctx context.Context, tx *sql.Tx, instance, account, id string, refs []harness.AssetRef) error {
	if len(refs) > channelproto.MaxReplyAttachments {
		return userError("too many channel attachments")
	}
	for position, ref := range refs {
		raw, err := json.Marshal(ref)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO harness_channel_images(instance,account,id,position,asset) VALUES(?,?,?,?,?)`, instance, account, id, position, raw); err != nil {
			return err
		}
	}
	return nil
}

func sendAcknowledged(ctx context.Context, p transport, send channelproto.Send) error {
	var ack struct {
		Sent bool `json:"sent"`
	}
	if err := p.Call(ctx, "send", send, &ack); err != nil {
		return err
	}
	if !ack.Sent {
		return userError("plugin did not acknowledge delivery")
	}
	return nil
}

func (m *Manager) sendReply(ctx context.Context, i *instance, p transport, auth channelproto.Auth, cfg Config, msg channelproto.Message, session, key, reply string, scheduled bool) error {
	rows, err := m.db.QueryContext(ctx, `SELECT position,asset,status FROM harness_channel_images WHERE instance=? AND account=? AND id=? ORDER BY position`, i.id, auth.Account, msg.ID)
	if err != nil {
		return err
	}
	type pendingAttachment struct {
		position int
		ref      harness.AssetRef
		status   string
	}
	var parts []pendingAttachment
	// No attachment leaves pending until the text has been acknowledged. Read
	// these durable receipts before sending anything, including on restart.
	textSent := false
	for rows.Next() {
		var part pendingAttachment
		var raw []byte
		if err = rows.Scan(&part.position, &raw, &part.status); err == nil {
			err = json.Unmarshal(raw, &part.ref)
		}
		if err != nil {
			rows.Close()
			return err
		}
		if part.status != "pending" {
			textSent = true
		}
		parts = append(parts, part)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	send := channelproto.Send{Auth: auth, Message: msg, Key: key, Text: reply, Options: cfg.Options}
	if reply != "" && !textSent {
		if err := sendAcknowledged(ctx, p, send); err != nil {
			return err
		}
	}
	i.mu.Lock()
	desc := i.manifest.Descriptor
	i.mu.Unlock()
	var failures []string
	noticeKey := key + "-image-notice"
	for _, part := range parts {
		if err := ctx.Err(); err != nil {
			return err
		}
		ref := part.ref
		image := NativeImage(ref)
		if !image {
			noticeKey = key + "-file-notice"
		}
		switch part.status {
		case "sent":
			continue
		case "failed", "upload_denied":
			// The failure notice itself may have been rate limited.
			failures = append(failures, attachmentFailure(desc, ref, part.status))
			continue
		case "pending", "rate_limited":
		default:
			return userError("attachment delivery requires review")
		}

		// Build a new request for each part. Never carry a previous attachment
		// into a different send, including a later text failure notice.
		request := channelproto.Send{Auth: auth, Message: msg, Options: cfg.Options}
		supported := (image && desc.OutboundImages) || (!image && desc.OutboundFiles)
		var path string
		var resolveErr error
		if supported && m.ResolveAttachment != nil && ref.SessionID == session && session != "" {
			path, resolveErr = m.ResolveAttachment(ctx, session, cfg.Workspace, ref)
		}
		if path == "" || resolveErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err = m.attachmentStatus(ctx, i.id, auth.Account, msg.ID, part.position, "failed"); err != nil {
				return err
			}
			failures = append(failures, attachmentFailure(desc, ref, "failed"))
			continue
		}
		if image {
			request.Key = key + "-image-" + strconv.Itoa(part.position)
			request.Image = &channelproto.Image{Path: path, SHA256: ref.SHA256, Size: ref.Size, MimeType: ref.MimeType}
		} else {
			request.Key = key + "-file-" + strconv.Itoa(part.position)
			request.File = &channelproto.File{Path: path, SHA256: ref.SHA256, Size: ref.Size, MimeType: ref.MimeType, Name: ref.Name}
		}
		if err = m.attachmentStatus(ctx, i.id, auth.Account, msg.ID, part.position, "sending"); err != nil {
			return err
		}
		err = sendAcknowledged(ctx, p, request)
		state := attachmentResult(ctx, err, scheduled)
		if saveErr := m.attachmentStatus(ctx, i.id, auth.Account, msg.ID, part.position, state); saveErr != nil {
			// A failed checkpoint is ambiguous. Never feed a retryable
			// transport error to the worker without a durable resume point.
			return saveErr
		}
		switch state {
		case "sent":
		case "failed", "upload_denied":
			failures = append(failures, attachmentFailure(desc, ref, state))
		default:
			return err
		}
	}
	if len(failures) != 0 {
		send.Key = noticeKey
		send.Text = "以下附件未发送成功：\n" + strings.Join(failures, "\n") + "\n请在桌面会话查看，系统不会自动重发。会话：" + session
		return sendAcknowledged(ctx, p, send)
	}
	return nil
}

func attachmentResult(ctx context.Context, err error, scheduled bool) string {
	switch {
	case err == nil:
		return "sent"
	case ctx.Err() != nil || errors.Is(err, channelproto.ErrAuthExpired):
		return "unknown"
	case scheduled && errors.Is(err, channelproto.ErrRateLimited):
		return "rate_limited"
	case errors.Is(err, channelproto.ErrPermissionDenied), errors.Is(err, channelproto.ErrInvalidCredentials),
		errors.Is(err, channelproto.ErrReplyUnavailable), errors.Is(err, channelproto.ErrRateLimited):
		// The outer message receipt records the definite rejection.
		return "rejected"
	case errors.Is(err, channelproto.ErrUploadDenied):
		return "upload_denied"
	case errors.Is(err, channelproto.ErrImageNotSent), errors.Is(err, channelproto.ErrFileNotSent), errors.Is(err, channelproto.ErrSendRejected):
		return "failed"
	default:
		return "unknown"
	}
}

func attachmentFailure(desc channelproto.Descriptor, ref harness.AssetRef, status string) string {
	name := "附件"
	if channelproto.ValidFileName(ref.Name) {
		name = ref.Name
	}
	reason := "文件不可用或上传失败"
	switch {
	case status == "upload_denied" && desc.ID == "feishu":
		reason = "请为飞书应用开通 im:resource:upload 并发布新版本"
	case status == "upload_denied":
		reason = "渠道拒绝了上传权限"
	case NativeImage(ref) && !desc.OutboundImages || !NativeImage(ref) && !desc.OutboundFiles:
		reason = "当前渠道插件不支持此类附件"
	case ref.Size <= 0:
		reason = "文件为空"
	case NativeImage(ref) && desc.ID == "feishu" && ref.Size > channelproto.FeishuMaxImageBytes:
		reason = "图片超过飞书 10 MiB 上限"
	case NativeImage(ref) && ref.Size > channelproto.MaxImageBytes:
		reason = "图片超过 20 MiB 上限"
	case ref.Size > channelproto.MaxFileBytes:
		reason = "文件超过 30 MiB 上限"
	}
	return fmt.Sprintf("• %s（%s）", name, reason)
}

func (m *Manager) attachmentStatus(ctx context.Context, instance, account, id string, position int, state string) error {
	persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	result, err := m.db.ExecContext(persist, `UPDATE harness_channel_images SET status=? WHERE instance=? AND account=? AND id=? AND position=?`, state, instance, account, id, position)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("attachment delivery receipt missing")
	}
	return nil
}
