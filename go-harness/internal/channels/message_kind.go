package channels

import (
	"context"
	"database/sql"
)

// MessageKindSchedule marks a host-authored scheduled notification. Inbound
// channel messages keep the empty kind whatever their provider id looks
// like: an id such as "schedule-chat-42" is ordinary user input.
const MessageKindSchedule = "schedule"

// MessageKindBotAlert marks a host-authored Bot approval or failure alert.
const MessageKindBotAlert = "bot_alert"

// migrateMessageKind adds the explicit message kind and the occurrence and
// schedule identity of scheduled notifications.
func migrateMessageKind(ctx context.Context, tx *sql.Tx) error {
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_table_info('harness_channel_messages') WHERE name='kind')`).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE harness_channel_messages ADD COLUMN kind TEXT NOT NULL DEFAULT '';
ALTER TABLE harness_channel_messages ADD COLUMN occurrence_id TEXT NOT NULL DEFAULT '';
ALTER TABLE harness_channel_messages ADD COLUMN schedule_id TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS harness_channel_occurrence ON harness_channel_messages(occurrence_id) WHERE kind='schedule'`); err != nil {
		return err
	}
	return markScheduleNotifications(ctx, tx)
}

// markScheduleNotifications classifies historical rows only when their origin
// is provable: the host-generated client id embeds the occurrence id (inbound
// rows always get a random "df-" id), or a blocked audit row names an
// occurrence that still exists. Anything else stays an ordinary message and
// keeps its deduplication record.
func markScheduleNotifications(ctx context.Context, tx *sql.Tx) error {
	var schedules bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='harness_schedule_occurrences')`).Scan(&schedules); err != nil {
		return err
	}
	blocked := `0`
	if schedules {
		blocked = `(client_id='' AND status='blocked' AND text='' AND context='' AND substr(id,10) IN (SELECT id FROM harness_schedule_occurrences))`
	}
	if _, err := tx.ExecContext(ctx, `UPDATE harness_channel_messages SET kind='schedule',occurrence_id=substr(id,10)
WHERE kind='' AND substr(id,1,9)='schedule-' AND (client_id IN ('df-schedule-'||substr(id,10),'deerflow-schedule-'||substr(id,10)) OR `+blocked+`)`); err != nil {
		return err
	}
	if !schedules {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE harness_channel_messages SET schedule_id=COALESCE((SELECT o.schedule_id FROM harness_schedule_occurrences o WHERE o.id=occurrence_id),'')
WHERE kind='schedule' AND schedule_id=''`)
	return err
}
