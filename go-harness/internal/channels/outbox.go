package channels

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/internal/automation"
)

// Scheduled notifications share one durable outbox, harness_channel_messages,
// with one status machine for every channel:
//
//	ready -> sending -> sent
//	              \-> unknown (ambiguous; never resent)
//	              \-> ready with backoff (known non-delivery), then a terminal
//	                  rate_limited / send_failed after maxScheduledDeliveryRetries
//	blocked / reply_unavailable are known non-deliveries recorded at admission.
//
// Two transports consume it. Plugin channels (empty delivery_mode) are pushed
// by the channel worker. External adapters such as Buzz (delivery_mode 'pull')
// poll, claim and acknowledge rows through the local management interface;
// their in-flight sends survive a daemon restart because the adapter is a
// separate process that may still acknowledge them. Plugin lifecycle changes
// (disable, workspace switch, login, logout) never touch pull rows.
//
// Notification rows are identified by kind='schedule' with their own
// occurrence_id and schedule_id, never by the id prefix (inbound provider ids
// may look alike) and never by joining schedule history (which is pruned).
const (
	DeliveryWorker = ""
	DeliveryPull   = "pull"

	maxScheduledDeliveryRetries = 3
	// pullSendLease quarantines a claimed pull send whose acknowledgement was
	// lost; it is then unknown and never replayed.
	pullSendLease = 5 * time.Minute
)

// retryAtSQL computes 30s, 2m and 8m backoff from the attempts already made.
const retryAtSQL = `?+30000*(1<<(2*delivery_attempts))`

// PullDelivery is one scheduled notification offered to an external adapter.
// Its JSON shape is the stable adapter protocol.
type PullDelivery struct {
	ID         string                        `json:"id"`
	ScheduleID string                        `json:"schedule_id"`
	Target     automation.NotificationTarget `json:"target"`
	Text       string                        `json:"text"`
	Status     string                        `json:"status"`
	Source     automation.Source             `json:"-"`
}

// DesktopDelivery is one scheduled notification queued for the desktop client.
type DesktopDelivery struct {
	ID              string `json:"id"`
	ScheduleID      string `json:"schedule_id"`
	ScheduleName    string `json:"schedule_name"`
	Workspace       string `json:"workspace"`
	SourceSessionID string `json:"source_session_id,omitempty"`
	TargetRoute     string `json:"target_route,omitempty"`
	RunSessionID    string `json:"run_session_id,omitempty"`
	Status          string `json:"status"`
	Trigger         string `json:"trigger,omitempty"`
	Due             string `json:"due,omitempty"`
	Text            string `json:"text"`
	DeliveryStatus  string `json:"delivery_status"`
	CreatedMS       int64  `json:"created_ms"`
}

type desktopDeliveryMeta struct {
	ScheduleName string `json:"schedule_name"`
	Status       string `json:"status"`
	Trigger      string `json:"trigger,omitempty"`
	Due          string `json:"due,omitempty"`
}

func migrateOutbox(ctx context.Context, tx *sql.Tx) error {
	var current bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_table_info('harness_channel_messages') WHERE name='delivery_mode')`).Scan(&current); err != nil {
		return err
	}
	if !current {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE harness_channel_messages ADD COLUMN delivery_mode TEXT NOT NULL DEFAULT '';
ALTER TABLE harness_channel_messages ADD COLUMN notify_source TEXT NOT NULL DEFAULT '';
ALTER TABLE harness_channel_messages ADD COLUMN delivery_updated_ms INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS harness_channel_pull_pending ON harness_channel_messages(instance,account,workspace,status) WHERE delivery_mode='pull'`); err != nil {
		return err
	}
	// Fold the former Buzz-only outbox into the shared one, then drop it.
	var legacy bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='harness_schedule_deliveries')`).Scan(&legacy); err != nil || !legacy {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO harness_channel_messages(instance,account,id,conversation,sender,context,text,status,reply,session_id,client_id,workspace,created_ms,delivery_mode,notify_source,delivery_updated_ms,kind,occurrence_id,schedule_id)
SELECT COALESCE(json_extract(CAST(target AS TEXT),'$.channel'),'buzz'),account,'schedule-'||id,COALESCE(json_extract(CAST(target AS TEXT),'$.conversation'),''),COALESCE(json_extract(CAST(target AS TEXT),'$.sender'),''),
COALESCE(json_extract(CAST(target AS TEXT),'$.reply_to'),''),'',CASE status WHEN 'delivered' THEN 'sent' ELSE status END,text,
COALESCE(json_extract(CAST(source AS TEXT),'$.session_id'),''),'df-schedule-'||id,workspace,updated_ms,'pull',CAST(source AS TEXT),updated_ms,'schedule',id,schedule_id FROM harness_schedule_deliveries`); err != nil {
		return err
	}
	// Verify every legacy row arrived with its identity and state before the
	// only other copy is dropped; otherwise keep the table and fail loudly.
	var missing int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM harness_schedule_deliveries d WHERE NOT EXISTS(SELECT 1 FROM harness_channel_messages m
WHERE m.kind='schedule' AND m.delivery_mode='pull' AND m.occurrence_id=d.id AND m.schedule_id=d.schedule_id AND m.account=d.account AND m.workspace=d.workspace
AND m.status=CASE d.status WHEN 'delivered' THEN 'sent' ELSE d.status END)`).Scan(&missing); err != nil {
		return err
	}
	if missing > 0 {
		return fmt.Errorf("scheduled delivery migration incomplete: %d rows did not migrate; harness_schedule_deliveries kept", missing)
	}
	_, err := tx.ExecContext(ctx, `DROP TABLE harness_schedule_deliveries`)
	return err
}

// EnqueuePullNotificationTx admits a notification for an external adapter in
// the caller's transaction. It performs no I/O.
func EnqueuePullNotificationTx(ctx context.Context, tx *sql.Tx, spec automation.Spec, occ automation.Occurrence) error {
	target := spec.Notify
	if target == nil || target.Channel == "" || target.Account == "" {
		return errors.New("pull notification requires a target channel and account")
	}
	if spec.Source == nil {
		return errors.New("pull notification requires a trusted schedule source")
	}
	source, err := json.Marshal(spec.Source)
	if err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	_, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO harness_channel_messages(instance,account,id,conversation,sender,context,text,status,reply,session_id,client_id,workspace,created_ms,delivery_mode,notify_source,delivery_updated_ms,kind,occurrence_id,schedule_id) VALUES(?,?,?,?,?,?,'','ready',?,?,?,?,?,'pull',?,?,'schedule',?,?)`,
		target.Channel, target.Account, "schedule-"+occ.ID, target.Conversation, target.Sender, target.ReplyTo, boundedText(automation.NotificationText(spec, occ)), occ.Outcome.SessionID, "df-schedule-"+occ.ID, spec.Workspace, now, string(source), now, occ.ID, occ.ScheduleID)
	return err
}

// EnqueueDesktopNotificationTx admits a scheduled notification for the desktop
// client in the caller's transaction. It performs no I/O.
func EnqueueDesktopNotificationTx(ctx context.Context, tx *sql.Tx, spec automation.Spec, occ automation.Occurrence) error {
	target := spec.Notify
	if target == nil || target.Channel != "desktop" {
		return errors.New("desktop notification requires a desktop target")
	}
	account := target.Account
	if account == "" {
		account = "local"
	}
	conversation := target.Conversation
	if conversation == "" {
		conversation = "desktop"
	}
	sender := target.Sender
	if sender == "" {
		sender = "desktop"
	}
	meta := desktopDeliveryMeta{
		ScheduleName: spec.Name,
		Status:       occ.Outcome.Status,
		Trigger:      occ.Trigger,
	}
	if !occ.Due.IsZero() {
		meta.Due = occ.Due.UTC().Format(time.RFC3339)
	}
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	var sourceJSON string
	if spec.Source != nil {
		raw, err := json.Marshal(spec.Source)
		if err != nil {
			return err
		}
		sourceJSON = string(raw)
	}
	now := time.Now().UnixMilli()
	_, err = tx.ExecContext(ctx, `INSERT INTO harness_channel_messages(instance,account,id,conversation,sender,context,text,status,reply,session_id,client_id,workspace,created_ms,delivery_mode,notify_source,delivery_updated_ms,kind,occurrence_id,schedule_id) VALUES('desktop',?,?,?,?,?,'','ready',?,?,?,?,?,'pull',?,?,'schedule',?,?)
ON CONFLICT(instance,account,id) DO UPDATE SET status='ready',reply=excluded.reply,context=excluded.context,session_id=excluded.session_id,delivery_updated_ms=excluded.delivery_updated_ms`,
		account, "schedule-"+occ.ID, conversation, sender, string(metaJSON), boundedText(automation.NotificationText(spec, occ)), occ.Outcome.SessionID, "df-schedule-"+occ.ID, spec.Workspace, now, sourceJSON, now, occ.ID, occ.ScheduleID)
	return err
}

// DesktopPending lists ready scheduled notifications queued for the desktop client.
func (m *Manager) DesktopPending(ctx context.Context, limit int) ([]DesktopDelivery, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 100 {
		limit = 100
	}
	rows, err := m.db.QueryContext(ctx, `SELECT m.occurrence_id,m.schedule_id,m.workspace,m.conversation,m.session_id,m.context,m.reply,m.status,m.created_ms
FROM harness_channel_messages m
WHERE m.delivery_mode='pull' AND m.instance='desktop' AND m.account='local' AND m.kind='schedule' AND m.status='ready'
ORDER BY m.created_ms,m.rowid LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DesktopDelivery{}
	for rows.Next() {
		var v DesktopDelivery
		var conversation, metaRaw string
		if err = rows.Scan(&v.ID, &v.ScheduleID, &v.Workspace, &conversation, &v.RunSessionID, &metaRaw, &v.Text, &v.DeliveryStatus, &v.CreatedMS); err != nil {
			return nil, err
		}
		switch conversation {
		case "bot_current":
			v.TargetRoute = "bot_current"
			v.SourceSessionID = "bot_current"
		case "", "desktop":
			v.TargetRoute = "desktop"
		default:
			v.TargetRoute = "origin"
			v.SourceSessionID = conversation
		}
		if metaRaw != "" {
			var meta desktopDeliveryMeta
			if json.Unmarshal([]byte(metaRaw), &meta) == nil {
				v.ScheduleName = meta.ScheduleName
				v.Status = meta.Status
				v.Trigger = meta.Trigger
				v.Due = meta.Due
			}
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// DesktopAck idempotently marks desktop scheduled notifications as delivered.
func (m *Manager) DesktopAck(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return automation.ErrInvalid
	}
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	for _, id := range ids {
		if id == "" {
			return automation.ErrInvalid
		}
		if _, err = tx.ExecContext(ctx, `UPDATE harness_channel_messages SET status='sent',delivery_updated_ms=? WHERE delivery_mode='pull' AND instance='desktop' AND account='local' AND kind='schedule' AND occurrence_id=? AND status='ready'`, now, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// PullPending lists ready notifications for one adapter account/workspace.
// Claimed sends whose acknowledgement was lost are first quarantined.
func (m *Manager) PullPending(ctx context.Context, instance, account, workspace string, limit int) ([]PullDelivery, error) {
	now := time.Now()
	if _, err := m.db.ExecContext(ctx, `UPDATE harness_channel_messages SET status='unknown',delivery_updated_ms=? WHERE delivery_mode='pull' AND status='sending' AND delivery_updated_ms<?`, now.UnixMilli(), now.Add(-pullSendLease).UnixMilli()); err != nil {
		return nil, err
	}
	rows, err := m.db.QueryContext(ctx, pullSelect+` WHERE m.delivery_mode='pull' AND m.instance=? AND m.account=? AND m.workspace=? AND m.status='ready' AND m.retry_at_ms<=? ORDER BY m.created_ms,m.rowid LIMIT ?`, instance, account, workspace, now.UnixMilli(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PullDelivery{}
	for rows.Next() {
		v, err := scanPull(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// PullGet reads one notification scoped to its adapter account/workspace.
func (m *Manager) PullGet(ctx context.Context, instance, account, workspace, id string) (PullDelivery, error) {
	v, err := scanPull(m.db.QueryRowContext(ctx, pullSelect+` WHERE m.delivery_mode='pull' AND m.instance=? AND m.account=? AND m.workspace=? AND m.id=?`, instance, account, workspace, "schedule-"+id))
	if errors.Is(err, sql.ErrNoRows) {
		return v, automation.ErrNotFound
	}
	return v, err
}

// PullBlock records that authorization no longer admits a ready notification.
func (m *Manager) PullBlock(ctx context.Context, instance, account, id string) error {
	_, err := m.db.ExecContext(ctx, `UPDATE harness_channel_messages SET status='blocked',delivery_updated_ms=? WHERE delivery_mode='pull' AND instance=? AND account=? AND id=? AND status='ready'`, time.Now().UnixMilli(), instance, account, "schedule-"+id)
	return err
}

// PullClaim moves a ready notification to sending for exactly one adapter.
func (m *Manager) PullClaim(ctx context.Context, instance, account, id string) error {
	r, err := m.db.ExecContext(ctx, `UPDATE harness_channel_messages SET status='sending',delivery_updated_ms=? WHERE delivery_mode='pull' AND instance=? AND account=? AND id=? AND status='ready' AND retry_at_ms<=?`, time.Now().UnixMilli(), instance, account, "schedule-"+id, time.Now().UnixMilli())
	if err != nil {
		return err
	}
	if n, err := r.RowsAffected(); err != nil || n != 1 {
		return errors.Join(err, automation.ErrConflict)
	}
	return nil
}

// PullAck records the adapter's outcome for a claimed send: sent (also
// accepted as the adapter's "delivered"), unknown, or ready for a known
// non-delivery, which is retried with backoff and then becomes send_failed.
// Repeating the outcome already recorded is idempotent.
func (m *Manager) PullAck(ctx context.Context, instance, account, id, outcome string) error {
	switch outcome {
	case "delivered":
		outcome = "sent"
	case "sent", "unknown", "ready":
	default:
		return automation.ErrInvalid
	}
	var status string
	var attempts int
	err := m.db.QueryRowContext(ctx, `SELECT status,delivery_attempts FROM harness_channel_messages WHERE delivery_mode='pull' AND instance=? AND account=? AND id=?`, instance, account, "schedule-"+id).Scan(&status, &attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return automation.ErrNotFound
	}
	if err != nil {
		return err
	}
	if status != "sending" {
		retried := outcome == "ready" && (status == "ready" || status == "send_failed") && attempts > 0
		if status == outcome || retried {
			return nil
		}
		return automation.ErrConflict
	}
	now := time.Now().UnixMilli()
	if outcome == "ready" {
		_, err = m.db.ExecContext(ctx, `UPDATE harness_channel_messages SET
status=CASE WHEN delivery_attempts<? THEN 'ready' ELSE 'send_failed' END,
retry_at_ms=CASE WHEN delivery_attempts<? THEN `+retryAtSQL+` ELSE 0 END,
delivery_attempts=delivery_attempts+1,delivery_updated_ms=?
WHERE delivery_mode='pull' AND instance=? AND account=? AND id=? AND status='sending'`, maxScheduledDeliveryRetries, maxScheduledDeliveryRetries, now, now, instance, account, "schedule-"+id)
		return err
	}
	_, err = m.db.ExecContext(ctx, `UPDATE harness_channel_messages SET status=?,delivery_updated_ms=? WHERE delivery_mode='pull' AND instance=? AND account=? AND id=? AND status='sending'`, outcome, now, instance, account, "schedule-"+id)
	return err
}

// ScheduleDeliveryStates returns the outbox status of each occurrence ID.
func (m *Manager) ScheduleDeliveryStates(ctx context.Context, occurrences []string) (map[string]string, error) {
	out := map[string]string{}
	if len(occurrences) == 0 {
		return out, nil
	}
	ids, _ := json.Marshal(occurrences)
	rows, err := m.db.QueryContext(ctx, `SELECT occurrence_id,status FROM harness_channel_messages WHERE kind='schedule' AND occurrence_id IN (SELECT value FROM json_each(?))`, string(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, status string
		if err = rows.Scan(&id, &status); err != nil {
			return nil, err
		}
		out[id] = status
	}
	return out, rows.Err()
}

// PruneScheduleDeliveries removes terminal scheduled notifications whose
// occurrence has left schedule history. In-flight rows are never removed.
func (m *Manager) PruneScheduleDeliveries(ctx context.Context) error {
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var schedules bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='harness_schedule_occurrences')`).Scan(&schedules); err != nil || !schedules {
		return err
	}
	// Only rows proven to be notifications; inbound messages keep their
	// deduplication records whatever their provider id looks like.
	const stale = `SELECT instance,account,id FROM harness_channel_messages WHERE kind='schedule' AND status NOT IN ('queued','ready','running','sending','waiting_task')
AND occurrence_id NOT IN (SELECT id FROM harness_schedule_occurrences)`
	if _, err = tx.ExecContext(ctx, `DELETE FROM harness_channel_images WHERE (instance,account,id) IN (`+stale+`)`); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM harness_channel_messages WHERE (instance,account,id) IN (`+stale+`)`); err != nil {
		return err
	}
	return tx.Commit()
}

// pullSelect reads the adapter protocol fields. Identity is stored on the row,
// so it survives schedule history retention and restarts.
const pullSelect = `SELECT m.occurrence_id,m.schedule_id,m.instance,m.account,m.conversation,m.sender,m.context,m.reply,m.status,m.notify_source FROM harness_channel_messages m`

func scanPull(row interface{ Scan(...any) error }) (PullDelivery, error) {
	var v PullDelivery
	var source string
	err := row.Scan(&v.ID, &v.ScheduleID, &v.Target.Channel, &v.Target.Account, &v.Target.Conversation, &v.Target.Sender, &v.Target.ReplyTo, &v.Text, &v.Status, &source)
	if err == nil {
		err = json.Unmarshal([]byte(source), &v.Source)
	}
	return v, err
}
