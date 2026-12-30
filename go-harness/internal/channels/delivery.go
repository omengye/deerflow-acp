package channels

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/omengye/deerflow-acp/go-harness/channelproto"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/automation"
	harnesssession "github.com/omengye/deerflow-acp/go-harness/internal/session"
)

func allowed(cfg Config, auth channelproto.Auth, sender string) bool {
	if sender == "" {
		return false
	}
	if auth.Owner != "" {
		return auth.Owner == sender
	}
	for _, id := range cfg.LegacyAllowed {
		if id == sender {
			return true
		}
	}
	return false
}
func (m *Manager) step(ctx context.Context, i *instance) error {
	i.mu.Lock()
	if !i.cfg.Enabled || len(i.auth.Secret) == 0 {
		i.mu.Unlock()
		return nil
	}
	if err := m.ensureProcess(ctx, i); err != nil {
		i.mu.Unlock()
		return err
	}
	p, auth, cursor, cfg := i.proc, i.auth, i.cursor, i.cfg
	independentPoll := i.manifest.Descriptor.IndependentPoll
	if independentPoll {
		m.startPollerLocked(ctx, i)
	}
	i.mu.Unlock()
	if stopped, err := m.sendReceipts(ctx, i, p, auth, cfg); err != nil {
		return err
	} else if stopped {
		// An optional receipt may have timed out and closed the plugin. Repair
		// transport and still dispatch work this step, even if more receipts
		// are pending, so repeated receipt failures cannot starve the task.
		i.mu.Lock()
		if ctx.Err() != nil || !i.cfg.Enabled || i.auth.Account != auth.Account || i.auth.Owner != auth.Owner || !harnesssession.SameWorkspace(i.cfg.Workspace, cfg.Workspace) {
			i.mu.Unlock()
			return ctx.Err()
		}
		err = m.ensureProcess(ctx, i)
		p = i.proc
		i.mu.Unlock()
		if err != nil {
			return err
		}
	}
	handled, err := m.process(ctx, i, p, auth, cfg)
	if err != nil || handled || independentPoll {
		return err
	}
	var batch channelproto.Batch
	if err = p.Call(ctx, "poll", channelproto.Poll{Auth: auth, Cursor: cursor, Options: cfg.Options}, &batch); err != nil {
		i.mu.Lock()
		if i.proc == p {
			i.proc.Close()
			i.proc = nil
		}
		i.mu.Unlock()
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if len(batch.Messages) > 500 || len(batch.Cursor) > 65536 {
		return userError("plugin batch exceeds bounds")
	}
	if err = m.accept(ctx, i, auth, cfg, batch); err != nil {
		return err
	}
	i.mu.Lock()
	i.connected = true
	i.lastSuccess = time.Now().UTC()
	i.lastError = ""
	i.mu.Unlock()
	_, err = m.sendReceipts(ctx, i, p, auth, cfg)
	return err
}
func (m *Manager) accept(ctx context.Context, i *instance, auth channelproto.Auth, cfg Config, batch channelproto.Batch) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	m.updateClockOffsetLocked(i, batch.ServerTimeMS)
	if i.auth.Account != auth.Account || !harnesssession.SameWorkspace(i.cfg.Workspace, cfg.Workspace) || i.cfg.ActiveSinceMS != cfg.ActiveSinceMS {
		return userError("channel account changed")
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var bound *channelproto.Auth
	bindingCutoff := cfg.ActiveSinceMS
	for _, msg := range batch.Messages {
		if msg.Group || msg.ID == "" || len(msg.ID) > 512 || msg.Sender == "" || len(msg.Sender) > 512 || msg.Conversation == "" || len(msg.Conversation) > 512 || len(msg.Context) > 8192 || !utf8.ValidString(msg.Text) || !utf8.ValidString(msg.QuotedText) {
			continue
		}
		feishu := i.manifest.ID == "feishu"
		if feishu && (msg.CreatedMS <= 0 || msg.CreatedMS < bindingCutoff) {
			continue
		}
		if !allowed(cfg, auth, msg.Sender) {
			if auth.Owner == "" && len(cfg.LegacyAllowed) == 0 && i.pairCode != "" && time.Now().Before(i.pairExpires) && !msg.Unsupported && len(msg.Attachments) == 0 && msg.QuotedText == "" && strings.TrimSpace(msg.Text) == "/pair "+i.pairCode {
				copy := auth
				copy.Owner = msg.Sender
				plain, _ := json.Marshal(copy)
				sealed, e := sealCredentials(plain)
				if e != nil {
					return e
				}
				if _, err = tx.ExecContext(ctx, `UPDATE harness_channels SET auth=? WHERE id=?`, sealed, i.id); err != nil {
					return err
				}
				if feishu {
					bindingCutoff = msg.CreatedMS + 1
					current := i.cfg
					current.ActiveSinceMS = bindingCutoff
					current.BindingEpoch = max(current.bindingEpoch()+1, bindingCutoff)
					raw, e := json.Marshal(current)
					if e != nil {
						return e
					}
					if _, err = tx.ExecContext(ctx, `UPDATE harness_channels SET config=? WHERE id=?`, raw, i.id); err != nil {
						return err
					}
				}
				bound = &copy
				auth = copy
			}
			continue
		}
		if feishu {
			if fields := strings.Fields(msg.Text); len(fields) > 0 && fields[0] == "/pair" {
				continue
			}
		}
		attachments, attachmentsOK := validateInboundAttachments(i.manifest.Descriptor, msg.Attachments)
		if !attachmentsOK {
			msg.Unsupported = true
			attachments = nil
		}
		status, reply, text := "queued", "", msg.Text
		if len(attachments) == 0 && controlCommand(text) {
			text = strings.TrimSpace(text)
		}
		if msg.QuotedText != "" && (len(attachments) > 0 || !hostCommand(text)) {
			if !strings.HasPrefix(msg.QuotedText, "【引用") {
				msg.QuotedText = "【引用消息】\n" + msg.QuotedText
			}
			if text != "" {
				text += "\n\n" + msg.QuotedText
			} else {
				text = msg.QuotedText
			}
		}
		if msg.Unsupported || (strings.TrimSpace(text) == "" && len(attachments) == 0) || len(text) > 16384 {
			status = "ready"
			reply = "This channel accepts text (up to 16 KiB), complete text quotes, images, files, and voice messages. Paste the quoted text and resend, or use the desktop for other attachments."
			if feishu {
				reply = "此渠道支持 16 KiB 以内文字，以及图片、文件、语音和图文消息。引用回复请粘贴完整原文，较长内容请分条发送，其他类型附件请在桌面端提交。"
			}
			text = ""
			attachments = nil
		}
		attachmentsJSON, err := marshalInboundAttachments(attachments)
		if err != nil {
			return err
		}
		if i.manifest.Descriptor.RequiresReplyContext && strings.TrimSpace(msg.Context) == "" {
			// Definitely unsendable input is recorded for dedupe, but must never
			// run tools or create an ambiguous-delivery fence for this conversation.
			status, reply = "ignored", ""
		}
		var duplicate bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM harness_channel_messages WHERE instance=? AND account=? AND id=?)`, i.id, auth.Account, msg.ID).Scan(&duplicate); err != nil {
			return err
		}
		if duplicate {
			continue
		}
		var count int
		if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM harness_channel_messages WHERE instance=? AND delivery_mode='' AND status IN ('queued','ready','running','sending','waiting_task')`, i.id).Scan(&count); err != nil {
			return err
		}
		if count >= 1000 {
			return userError("channel inbox is full; cursor not advanced")
		}
		_, _, explicitCommand := commandDecision(text)
		if status == "queued" && len(attachments) == 0 && (msg.QuotedText == "" || explicitCommand) {
			d := Dispatch{i.id, auth.Account, msg.Conversation, msg.Sender, cfg.Workspace, msg.ID, i.revision}
			text, err = bindApprovalShortcut(ctx, tx, d, text, msg.CreatedMS)
			if err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO harness_channel_messages(instance,account,id,conversation,sender,context,text,status,reply,client_id,workspace,created_ms,binding_since_ms,attachments) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, i.id, auth.Account, msg.ID, msg.Conversation, msg.Sender, msg.Context, text, status, reply, "df-"+rand.Text(), cfg.Workspace, time.Now().UnixMilli(), cfg.bindingEpoch(), attachmentsJSON)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO harness_channel_admissions VALUES(?,?,?,?)`, i.id, auth.Account, msg.ID, effectiveApproval(cfg, auth)); err != nil {
			return err
		}
		msg.Attachments = attachments
		if i.manifest.supportsTaskMessages() && status == "queued" && wantsReceipt(msg) {
			if _, err = tx.ExecContext(ctx, `INSERT INTO harness_channel_receipts(instance,account,id,client_id,status) VALUES(?,?,?,?,'pending')`, i.id, auth.Account, msg.ID, "df-receipt-"+rand.Text()); err != nil {
				return err
			}
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE harness_channels SET cursor=? WHERE id=?`, batch.Cursor, i.id); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	i.cursor = batch.Cursor
	if bound != nil {
		i.auth = *bound
		i.cfg.ActiveSinceMS = bindingCutoff
		if i.manifest.ID == "feishu" {
			i.cfg.BindingEpoch = max(i.cfg.bindingEpoch()+1, bindingCutoff)
		}
		i.pairCode = ""
	}
	return nil
}
func (m *Manager) process(ctx context.Context, i *instance, p transport, auth channelproto.Auth, cfg Config) (bool, error) {
	var msg channelproto.Message
	var state, reply, session, key, workspace, kind, offered, rawAttachments string
	i.mu.Lock()
	if auth.Account != i.auth.Account || auth.Owner != i.auth.Owner || !harnesssession.SameWorkspace(cfg.Workspace, i.cfg.Workspace) {
		i.mu.Unlock()
		return false, userError("channel identity changed")
	}
	cfg = i.cfg
	revision := i.revision
	clockOffsetMS := i.clockOffsetMS
	busy := i.active != nil
	requiresContext := i.manifest.Descriptor.RequiresReplyContext
	i.mu.Unlock()
	controlSQL := `(attachments='' AND (trim(m.text) IN ('/status','/stop','/help','/permission') OR trim(m.text) LIKE '/permission %'))`
	query := `SELECT id,conversation,sender,context,text,status,reply,session_id,client_id,workspace,kind,offered_confirmation,attachments FROM harness_channel_messages m WHERE instance=? AND account=? AND m.delivery_mode='' AND status IN ('queued','ready') AND ((` + controlSQL + `) OR (NOT EXISTS(SELECT 1 FROM harness_channel_messages u WHERE u.instance=m.instance AND u.account=m.account AND u.conversation=m.conversation AND u.sender=m.sender AND u.workspace=m.workspace AND u.status IN ('unknown','running','sending') AND u.kind NOT IN ('schedule','bot_alert')))) AND m.retry_at_ms<=` + strconv.FormatInt(time.Now().UnixMilli(), 10)
	if busy {
		query += ` AND (status='ready' OR (` + controlSQL + `))`
	}
	query += ` ORDER BY CASE WHEN (` + controlSQL + `) THEN 0 ELSE 1 END,rowid LIMIT 1`
	err := m.db.QueryRowContext(ctx, query, i.id, auth.Account).Scan(&msg.ID, &msg.Conversation, &msg.Sender, &msg.Context, &msg.Text, &state, &reply, &session, &key, &workspace, &kind, &offered, &rawAttachments)
	empty := errors.Is(err, sql.ErrNoRows)
	if err == nil && rawAttachments != "" {
		msg.Attachments, err = unmarshalInboundAttachments(rawAttachments)
		if err != nil {
			return false, err
		}
	}
	if !busy && m.Continue != nil && i.manifest.supportsTaskMessages() && (empty || err == nil && state == "queued" && !hostCommand(msg.Text)) {
		if handled, waitErr := m.continueWaiting(ctx, i, auth, cfg, revision); handled || waitErr != nil {
			return handled, waitErr
		}
	}
	if empty {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	launched := false
	// Any exit after a durable claim must leave a reviewable receipt, even if a
	// session lookup or the first terminal write fails. Never strand 'running'.
	defer func() {
		if launched {
			return
		}
		persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_, _ = m.db.ExecContext(persist, `UPDATE harness_channel_messages SET status='unknown' WHERE instance=? AND account=? AND id=? AND status IN ('running','sending')`, i.id, auth.Account, msg.ID)
	}()
	if !allowed(cfg, auth, msg.Sender) || !harnesssession.SameWorkspace(workspace, cfg.Workspace) || (requiresContext && strings.TrimSpace(msg.Context) == "") {
		_, err = m.db.ExecContext(ctx, `UPDATE harness_channel_messages SET status='ignored' WHERE instance=? AND account=? AND id=?`, i.id, auth.Account, msg.ID)
		return true, err
	}
	if state == "queued" {
		claim, e := m.db.ExecContext(ctx, `UPDATE harness_channel_messages SET status='running' WHERE instance=? AND account=? AND id=? AND status='queued'`, i.id, auth.Account, msg.ID)
		if e != nil {
			return true, e
		}
		if n, e := claim.RowsAffected(); e != nil || n != 1 {
			return true, e
		}
		var botTarget BotTarget
		if m.ResolveBotTarget != nil && auth.Owner != "" && auth.Owner == msg.Sender {
			botTarget, err = m.ResolveBotTarget(ctx, i.id, auth.Account, msg.Sender)
			if err != nil {
				return true, err
			}
		}
		if botTarget.Bound {
			session = botTarget.SessionID
			if _, e := m.db.ExecContext(ctx, `UPDATE harness_channel_messages SET bot_bridged=1 WHERE instance=? AND account=? AND id=?`, i.id, auth.Account, msg.ID); e != nil {
				return true, e
			}
		} else {
			err = m.db.QueryRowContext(ctx, `SELECT session_id FROM harness_channel_threads WHERE instance=? AND account=? AND conversation=? AND sender=? AND workspace=?`, i.id, auth.Account, msg.Conversation, msg.Sender, cfg.Workspace).Scan(&session)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return true, err
			}
		}
		dispatch := Dispatch{i.id, auth.Account, msg.Conversation, msg.Sender, cfg.Workspace, msg.ID, revision}
		ctx = WithDispatch(ctx, dispatch)
		if botTarget.Bound {
			ctx = WithBotBridge(ctx, botTarget)
		}
		if len(msg.Attachments) == 0 && controlCommand(msg.Text) {
			if err = m.control(ctx, i, auth, cfg, msg, session); err != nil {
				return true, err
			}
		} else if async, _ := ctx.Value(asyncDispatchKey{}).(bool); async {
			runCtx, active := newActiveDispatch(ctx, auth, cfg, msg)
			i.mu.Lock()
			if i.revision != dispatch.Revision || i.auth.Account != auth.Account || i.auth.Owner != auth.Owner {
				i.mu.Unlock()
				active.cancel()
				return true, userError("channel policy changed before dispatch")
			}
			i.active = active
			i.mu.Unlock()
			launched = true
			go func() {
				defer m.wakeWorker(i)
				defer close(active.done)
				defer active.cancel()
				_ = m.execute(ctx, runCtx, i, auth, cfg, msg, session)
			}()
			return true, nil
		} else {
			if err = m.execute(ctx, ctx, i, auth, cfg, msg, session); err != nil {
				return true, err
			}
		}
		if err = m.db.QueryRowContext(ctx, `SELECT reply,session_id,offered_confirmation FROM harness_channel_messages WHERE instance=? AND account=? AND id=?`, i.id, auth.Account, msg.ID).Scan(&reply, &session, &offered); err != nil {
			return true, err
		}
	}
	if ctx.Err() != nil {
		return true, ctx.Err()
	}
	claim, err := m.db.ExecContext(ctx, `UPDATE harness_channel_messages SET status='sending' WHERE instance=? AND account=? AND id=? AND status='ready'`, i.id, auth.Account, msg.ID)
	if err != nil {
		return true, err
	}
	if n, e := claim.RowsAffected(); e != nil || n != 1 {
		return true, e
	}
	// A command offer may come from a prompt, /status, /review, a resumed
	// run or a delayed task. The sending claim fences desktop policy changes.
	if strings.HasPrefix(offered, commandCodePrefix) {
		i.mu.Lock()
		current, enabled := i.revision, i.commandReviewEnabled()
		i.mu.Unlock()
		d := Dispatch{i.id, auth.Account, msg.Conversation, msg.Sender, workspace, msg.ID, current}
		valid, err := m.validCommandOffers(ctx, d, session, offered, reply)
		if err != nil {
			return true, err
		}
		if !enabled || !valid {
			reply = "命令审批已失效，请发送 /status 查看。"
			if _, err := m.db.ExecContext(ctx, `UPDATE harness_channel_messages SET reply=?,offered_confirmation='' WHERE instance=? AND account=? AND id=? AND status='sending'`, reply, i.id, auth.Account, msg.ID); err != nil {
				return true, err
			}
		}
	}
	scheduled := kind == MessageKindSchedule || kind == MessageKindBotAlert
	err = m.sendReply(ctx, i, p, auth, cfg, msg, session, key, reply, scheduled)
	terminal := "sent"
	if err != nil {
		terminal = "unknown"
		if i.manifest.ID == "feishu" {
			// Only explicit provider rejections are known to be unsent.
			// A lost response always retains the review fence.
			switch {
			case errors.Is(err, channelproto.ErrPermissionDenied):
				terminal = "permission_denied"
			case errors.Is(err, channelproto.ErrReplyUnavailable):
				terminal = "reply_unavailable"
			case errors.Is(err, channelproto.ErrRateLimited):
				terminal = "rate_limited"
			case errors.Is(err, channelproto.ErrInvalidCredentials):
				terminal = "invalid_credentials"
			case errors.Is(err, channelproto.ErrSendRejected):
				terminal = "send_rejected"
			}
		}
	}
	if scheduled && err != nil && errors.Is(err, channelproto.ErrRateLimited) {
		// Only the refused part is unsent. sendReply resumes from the
		// persisted attachment receipts without replaying the whole reply.
		terminal = "rate_limited"
	}
	persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if scheduled && terminal == "rate_limited" {
		// Requeue with 30s, 2m and 8m backoff, then keep the terminal status.
		_, saveErr := m.db.ExecContext(persist, `UPDATE harness_channel_messages SET
status=CASE WHEN delivery_attempts<?1 THEN 'ready' ELSE 'rate_limited' END,
retry_at_ms=CASE WHEN delivery_attempts<?1 THEN ?2+30000*(1<<(2*delivery_attempts)) ELSE 0 END,
delivery_attempts=delivery_attempts+1
WHERE instance=?3 AND account=?4 AND id=?5 AND status='sending'`, maxScheduledDeliveryRetries, time.Now().UnixMilli(), i.id, auth.Account, msg.ID)
		i.mu.Lock()
		if i.proc == p {
			i.proc.Close()
			i.proc = nil
		}
		i.mu.Unlock()
		return true, errors.Join(err, saveErr)
	}
	_, saveErr := m.db.ExecContext(persist, `UPDATE harness_channel_messages SET status=?1,
confirmation_sent_ms=CASE WHEN ?1='sent' AND offered_confirmation<>'' THEN ?2 ELSE 0 END
WHERE instance=?3 AND account=?4 AND id=?5 AND status='sending'`, terminal, time.Now().UnixMilli()+clockOffsetMS, i.id, auth.Account, msg.ID)
	if err != nil {
		i.mu.Lock()
		if i.proc == p {
			i.proc.Close()
			i.proc = nil
		}
		i.mu.Unlock()
	}
	return true, errors.Join(err, saveErr)
}

func boundedText(text string) string {
	if len(text) > 10000 {
		r := []rune(text)
		return string(r[:min(2400, len(r))]) + "\n[truncated; see desktop session]"
	}
	return text
}
func (m *Manager) History(ctx context.Context, id string) (any, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT id,account,sender,status,session_id,created_ms,workspace FROM harness_channel_messages WHERE instance=? AND delivery_mode='' AND history_deleted=0 ORDER BY rowid DESC LIMIT 100`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []any{}
	for rows.Next() {
		var msg, account, sender, status, session, workspace string
		var ms int64
		if err = rows.Scan(&msg, &account, &sender, &status, &session, &ms, &workspace); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{"id": msg, "account": account, "sender": sender, "status": status, "session_id": session, "created_ms": ms, "workspace": workspace})
	}
	return out, rows.Err()
}
func (m *Manager) Review(ctx context.Context, id, msg string) error {
	i, err := m.get(id)
	if err != nil {
		return err
	}
	i.mu.Lock()
	account := i.auth.Account
	i.mu.Unlock()
	return m.ReviewMessage(ctx, id, account, msg)
}
func (m *Manager) ReviewMessage(ctx context.Context, id, account, msg string) error {
	r, err := m.db.ExecContext(ctx, `UPDATE harness_channel_messages SET status='reviewed' WHERE instance=? AND account=? AND id=? AND status='unknown' AND delivery_mode=''`, id, account, msg)
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err == nil && n != 1 {
		return userError("unknown channel message not found")
	}
	return err
}
func (m *Manager) CanNotify(target *automation.NotificationTarget) bool {
	if target == nil {
		return false
	}
	i, err := m.get(target.Channel)
	if err != nil {
		return false
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.cfg.Enabled && i.auth.Account == target.Account && allowed(i.cfg, i.auth, target.Sender) && target.Conversation != ""
}
func (m *Manager) LegacyTarget(sender string) *automation.NotificationTarget {
	i, err := m.get("wechat")
	if err != nil {
		return nil
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	return &automation.NotificationTarget{Channel: "wechat", Account: i.auth.Account, Conversation: sender, Sender: sender}
}

// This callback only uses the caller's transaction, never plugin/network I/O.
func (m *Manager) EnqueueNotificationTx(ctx context.Context, tx *sql.Tx, spec automation.Spec, occ automation.Occurrence) error {
	target := spec.Notify
	if target == nil {
		return nil
	}
	var rawCfg, rawAuth, rawManifest []byte
	err := tx.QueryRowContext(ctx, `SELECT config,auth,manifest FROM harness_channels WHERE id=?`, target.Channel).Scan(&rawCfg, &rawAuth, &rawManifest)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var cfg Config
	var auth channelproto.Auth
	var manifest Manifest
	if err = json.Unmarshal(rawManifest, &manifest); err != nil {
		return err
	}
	if err = json.Unmarshal(rawCfg, &cfg); err != nil {
		return err
	}
	// A declined notification is a terminal audit record for the original
	// destination. Its status belongs to the delivery, not to the task result.
	recordBlocked := func() error {
		if manifest.ID != "feishu" {
			return nil
		}
		_, e := tx.ExecContext(ctx, `INSERT OR IGNORE INTO harness_channel_messages(instance,account,id,conversation,sender,context,text,status,session_id,client_id,workspace,created_ms,kind,occurrence_id,schedule_id) VALUES(?,?,?,?,?,'','','blocked',?,'',?,?,'schedule',?,?)`, target.Channel, target.Account, "schedule-"+occ.ID, target.Conversation, target.Sender, occ.Outcome.SessionID, spec.Workspace, time.Now().UnixMilli(), occ.ID, occ.ScheduleID)
		return e
	}
	if !cfg.Enabled || len(rawAuth) == 0 {
		return recordBlocked()
	}
	plain, err := openCredentials(rawAuth)
	if err != nil {
		if manifest.ID == "feishu" {
			return recordBlocked()
		}
		return err
	}
	if err = json.Unmarshal(plain, &auth); err != nil {
		if manifest.ID == "feishu" {
			return recordBlocked()
		}
		return err
	}
	copyTarget := *target
	if copyTarget.Account == "" && copyTarget.Channel == "wechat" {
		// Upgraded legacy targets bind the currently logged-in WeChat account.
		copyTarget.Account = auth.Account
	}
	target = &copyTarget
	if auth.Account != target.Account || !allowed(cfg, auth, target.Sender) || !harnesssession.SameWorkspace(cfg.Workspace, spec.Workspace) {
		return recordBlocked()
	}
	var contextToken string
	if manifest.ID == "feishu" {
		if src := spec.Source; src != nil && src.Kind == target.Channel && !allowsSchedule(cfg, auth, *src, true) {
			return recordBlocked()
		}
		var bindingSince int64
		err = tx.QueryRowContext(ctx, `SELECT context,binding_since_ms FROM harness_channel_messages WHERE instance=? AND delivery_mode='' AND account=? AND conversation=? AND sender=? AND workspace=? AND id=? AND history_deleted=0`, target.Channel, target.Account, target.Conversation, target.Sender, cfg.Workspace, target.ReplyTo).Scan(&contextToken, &bindingSince)
		if err == nil && bindingSince != cfg.bindingEpoch() {
			// Returning to a previous account/workspace must not reauthorize
			// old replies, including when two changes share a millisecond.
			return recordBlocked()
		}
	} else {
		err = tx.QueryRowContext(ctx, `SELECT context FROM harness_channel_messages WHERE instance=? AND delivery_mode='' AND account=? AND conversation=? AND sender=? AND context<>'' ORDER BY rowid DESC LIMIT 1`, target.Channel, target.Account, target.Conversation, target.Sender).Scan(&contextToken)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	state := "ready"
	if contextToken == "" && (manifest.ID == "feishu" || manifest.Descriptor.RequiresReplyContext) {
		// No provider send was attempted, so the outcome is known: unsent. A
		// missing reply context must not fence later work in the same chat.
		state = "reply_unavailable"
	}
	occ.Outcome.Text = attachmentText(occ.Outcome.Text, occ.Outcome.Attachments)
	reply := boundedText(automation.NotificationText(spec, occ))
	inserted, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO harness_channel_messages(instance,account,id,conversation,sender,context,text,status,reply,session_id,client_id,workspace,created_ms,kind,occurrence_id,schedule_id) VALUES(?,?,?,?,?,?,'',?,?,?,?,?,?,'schedule',?,?)`, target.Channel, target.Account, "schedule-"+occ.ID, target.Conversation, target.Sender, contextToken, state, reply, occ.Outcome.SessionID, "df-schedule-"+occ.ID, cfg.Workspace, time.Now().UnixMilli(), occ.ID, occ.ScheduleID)
	if err != nil {
		return err
	}
	if n, err := inserted.RowsAffected(); err != nil || n != 1 {
		return err
	}
	return saveAttachmentsTx(ctx, tx, target.Channel, target.Account, "schedule-"+occ.ID, occ.Outcome.Attachments)
}

func (m *Manager) execute(parent, ctx context.Context, i *instance, auth channelproto.Auth, cfg Config, msg channelproto.Message, session string) error {
	defer func() {
		persist, cancel := context.WithTimeout(context.WithoutCancel(parent), 10*time.Second)
		defer cancel()
		_, _ = m.db.ExecContext(persist, `UPDATE harness_channel_messages AS m SET status=CASE WHEN EXISTS(SELECT 1 FROM harness_channel_runs r WHERE r.instance=m.instance AND r.account=m.account AND r.id=m.id) THEN 'waiting_task' ELSE 'unknown' END WHERE instance=? AND account=? AND id=? AND status='running'`, i.id, auth.Account, msg.ID)
	}()
	var admitted string
	e := m.db.QueryRowContext(parent, `SELECT approval FROM harness_channel_admissions WHERE instance=? AND account=? AND id=?`, i.id, auth.Account, msg.ID).Scan(&admitted)
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		return e
	}
	approval := harness.LimitApproval(admitted, effectiveApproval(cfg, auth))
	botTarget, botBridged := BotBridgeFromContext(ctx)
	runWorkspace := cfg.Workspace
	if botBridged {
		if botTarget.Workspace != "" {
			runWorkspace = botTarget.Workspace
		}
		if botTarget.Approval != "" {
			approval = harness.LimitApproval(approval, botTarget.Approval)
		}
	}
	if !harness.ValidApproval(approval) {
		// Unrecognized or missing admission records must not acquire a new mode.
		_, err := m.db.ExecContext(parent, `UPDATE harness_channel_messages SET status='ready',reply=? WHERE instance=? AND account=? AND id=? AND status='running'`,
			"消息的权限记录无效，未执行。请重新发送。", i.id, auth.Account, msg.ID)
		return err
	}
	if len(msg.Attachments) > 0 {
		contents, notice, prepErr := m.prepareInboundContent(ctx, i, auth, cfg, msg)
		if prepErr != nil {
			return prepErr
		}
		if notice != "" {
			persist, cancel := context.WithTimeout(context.WithoutCancel(parent), 10*time.Second)
			defer cancel()
			_, err := m.db.ExecContext(persist, `UPDATE harness_channel_messages SET status='ready',reply=?,session_id=? WHERE instance=? AND account=? AND id=? AND status='running'`,
				boundedText(notice), session, i.id, auth.Account, msg.ID)
			m.wakeWorker(i)
			return err
		}
		ctx = WithInboundContent(ctx, contents)
	}
	ctx, feedback := m.withFeedback(ctx, i, auth, cfg, msg)
	defer feedback.close()
	out, runErr := m.run(ctx, session, runWorkspace, msg.Text, approval, func(id string) error {
		tx, e := m.db.BeginTx(ctx, nil)
		if e != nil {
			return e
		}
		defer tx.Rollback()
		if !botBridged {
			if _, e = tx.ExecContext(ctx, `INSERT INTO harness_channel_threads VALUES(?,?,?,?,?,?) ON CONFLICT(instance,account,conversation,sender,workspace) DO UPDATE SET session_id=excluded.session_id`, i.id, auth.Account, msg.Conversation, msg.Sender, cfg.Workspace, id); e != nil {
				return e
			}
		}
		if _, e = tx.ExecContext(ctx, `UPDATE harness_channel_messages SET session_id=? WHERE instance=? AND account=? AND id=?`, id, i.id, auth.Account, msg.ID); e != nil {
			return e
		}
		if e = tx.Commit(); e != nil {
			return e
		}
		session = id
		return nil
	})
	reply := out.Text
	// Keep host-authored commands (especially /review) byte-for-byte intact.
	if out.RunID != "" || len(out.Attachments) != 0 {
		reply = attachmentText(reply, out.Attachments)
	}
	if runErr != nil || out.Status != "completed" {
		notice := out.Attention
		if notice == "" {
			notice = "任务需要在桌面端检查权限或恢复状态。会话：" + session + "\n请打开设置 > 渠道，选择此渠道并查看最近会话。也可发送 /new 开始新会话。"
		}
		reply = attentionReply(notice, reply)
	}
	if strings.TrimSpace(reply) == "" {
		if len(out.Attachments) == 0 {
			reply = "Completed. Desktop session: " + session
		} else {
			reply = ""
		}
	}
	reply = boundedText(reply)
	persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	terminal := "ready"
	if parent.Err() != nil {
		terminal = "unknown"
	}
	tx, err := m.db.BeginTx(persist, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if i.manifest.supportsTaskMessages() && m.Continue != nil && out.RunID != "" {
		var otherWaiting bool
		err = tx.QueryRowContext(persist, `SELECT EXISTS(SELECT 1 FROM harness_channel_runs r JOIN harness_channel_messages m USING(instance,account,id) WHERE r.run_id=? AND m.status='waiting_task')`, out.RunID).Scan(&otherWaiting)
		if err != nil {
			return err
		}
		if otherWaiting {
			reply = "原任务的结果将回复到发起任务的消息。"
			out.Attachments = nil
			out.ConfirmationCode = ""
		} else if out.WaitForTasks {
			change, err := tx.ExecContext(persist, `UPDATE harness_channel_runs SET notice='pending' WHERE instance=? AND account=? AND id=? AND session_id=? AND run_id=?`, i.id, auth.Account, msg.ID, session, out.RunID)
			if err != nil {
				return err
			}
			if n, err := change.RowsAffected(); err != nil || n != 1 {
				return errors.Join(harness.ErrExecutionConflict, err)
			}
			terminal = "waiting_task"
		}
	}
	if parent.Err() != nil && terminal == "unknown" {
		// No outbound answer was attempted. A durable admission can recover its
		// committed result even when the shutdown interrupted this callback.
		var bound bool
		if err = tx.QueryRowContext(persist, `SELECT EXISTS(SELECT 1 FROM harness_channel_runs WHERE instance=? AND account=? AND id=?)`, i.id, auth.Account, msg.ID).Scan(&bound); err != nil {
			return err
		}
		if bound {
			terminal = "waiting_task"
		}
	}
	updated, err := tx.ExecContext(persist, `UPDATE harness_channel_messages SET status=?,reply=?,session_id=?,offered_confirmation=? WHERE instance=? AND account=? AND id=? AND status='running'`, terminal, reply, session, out.ConfirmationCode, i.id, auth.Account, msg.ID)
	if err != nil {
		return err
	}
	if n, e := updated.RowsAffected(); e != nil || n != 1 {
		return e
	}
	// A recovered waiting run reconstructs all its committed outputs. Save
	// them only with the final ready reply, including on shutdown.
	if terminal == "ready" {
		if err = saveAttachmentsTx(persist, tx, i.id, auth.Account, msg.ID, out.Attachments); err != nil {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	// The answer is ready even if the independent feedback process is still
	// cancelling typing. Do not wait for that optional network operation to send.
	m.wakeWorker(i)
	return nil
}

// Preserve a complete confirmation even when model prose needs truncation.
func attentionReply(notice, text string) string {
	if len(notice) > 9000 {
		return "确认详情过长，请在桌面端查看并处理。"
	}
	remaining := 9900 - len(notice)
	if len(text) > remaining {
		text = text[:remaining]
		for !utf8.ValidString(text) {
			text = text[:len(text)-1]
		}
		text += "\n[truncated; see desktop session]"
	}
	return notice + "\n\n" + text
}
