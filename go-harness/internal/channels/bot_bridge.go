package channels

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
)

// BotTarget describes a channel owner's explicit binding to the Bot home.
type BotTarget struct {
	Bound         bool
	SessionID     string
	Workspace     string
	Approval      string
	AllowNewTopic bool
}

type botBridgeKey struct{}

// WithBotBridge marks a single channel execution as routed to the Bot home.
func WithBotBridge(ctx context.Context, target BotTarget) context.Context {
	if !target.Bound {
		return ctx
	}
	return context.WithValue(ctx, botBridgeKey{}, target)
}

// BotBridgeFromContext reports whether ctx is a Bot-bridged channel execution.
func BotBridgeFromContext(ctx context.Context) (BotTarget, bool) {
	t, ok := ctx.Value(botBridgeKey{}).(BotTarget)
	return t, ok && t.Bound
}

func migrateBotBridged(ctx context.Context, tx *sql.Tx) error {
	for _, table := range []string{"harness_channel_messages", "harness_channel_runs"} {
		var exists bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_table_info('"+table+"') WHERE name='bot_bridged')").Scan(&exists); err != nil {
			return err
		}
		if !exists {
			if _, err := tx.ExecContext(ctx, "ALTER TABLE "+table+" ADD COLUMN bot_bridged INTEGER NOT NULL DEFAULT 0"); err != nil {
				return err
			}
		}
	}
	return nil
}

// PairedIdentity returns the authenticated, owner-paired private identity for
// an installed channel instance. Unpaired or legacy-only channels return false.
func (m *Manager) PairedIdentity(id string) (account, owner, workspace string, ok bool) {
	i, err := m.get(id)
	if err != nil {
		return "", "", "", false
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if len(i.auth.Secret) == 0 || i.auth.Account == "" || i.auth.Owner == "" {
		return "", "", "", false
	}
	return i.auth.Account, i.auth.Owner, i.cfg.Workspace, true
}

// EnqueueBotAlert durably enqueues an idempotent outbound Bot alert to the
// paired owner's latest private conversation on instanceID.
func (m *Manager) EnqueueBotAlert(ctx context.Context, instanceID, account, sender, dedupeID, sessionID, text string) (bool, error) {
	dedupeID = strings.TrimSpace(dedupeID)
	text = strings.TrimSpace(secrets.Mask(text))
	if instanceID == "" || account == "" || sender == "" || dedupeID == "" || text == "" {
		return false, nil
	}
	i, err := m.get(instanceID)
	if err != nil {
		return false, nil
	}
	i.mu.Lock()
	if !i.cfg.Enabled || len(i.auth.Secret) == 0 || i.auth.Account != account || i.auth.Owner != sender {
		i.mu.Unlock()
		return false, nil
	}
	cfg := i.cfg
	manifest := i.manifest
	i.mu.Unlock()

	var conversation, contextToken, workspace string
	err = m.db.QueryRowContext(ctx, `SELECT conversation,context,workspace FROM harness_channel_messages
 WHERE instance=? AND delivery_mode='' AND account=? AND sender=? AND conversation<>'' AND history_deleted=0
 ORDER BY rowid DESC LIMIT 1`, instanceID, account, sender).Scan(&conversation, &contextToken, &workspace)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if workspace == "" {
		workspace = cfg.Workspace
	}
	state := "ready"
	if contextToken == "" && (manifest.ID == "feishu" || manifest.Descriptor.RequiresReplyContext) {
		state = "reply_unavailable"
	}
	res, err := m.db.ExecContext(ctx, `INSERT OR IGNORE INTO harness_channel_messages(
 instance,account,id,conversation,sender,context,text,status,reply,session_id,client_id,workspace,created_ms,kind,bot_bridged)
 VALUES(?,?,?,?,?,?,'',?,?,?,?,?,?,'bot_alert',1)`,
		instanceID, account, dedupeID, conversation, sender, contextToken, state, boundedText(text), sessionID, "df-"+dedupeID, workspace, time.Now().UnixMilli())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	if state == "ready" {
		m.wakeWorker(i)
	}
	return true, nil
}
