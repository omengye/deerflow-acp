package runtime

import (
	"context"
	"database/sql"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

type channelSessionHistory struct {
	instance, account string
	releaseLocal      bool
}

// DeleteChannelSession removes one account's history. The caller can also
// release its local transcript when the provider session has no other owners.
func (s *Service) DeleteChannelSession(ctx context.Context, instance, account, id string) (bool, error) {
	if instance == "" || account == "" || id == "" {
		return false, harness.ErrInvalidInput
	}
	history := channelSessionHistory{instance: instance, account: account}
	_, err := s.deleteDetachedSession(ctx, id, &history, nil)
	return err == nil && history.releaseLocal, err
}

func (h *channelSessionHistory) remove(ctx context.Context, tx *sql.Tx, id string) error {
	scope := []any{h.instance, h.account, id}
	const pluginScope = ` WHERE instance=? AND account=? AND session_id=? AND delivery_mode=''`
	const messages = ` FROM harness_channel_messages` + pluginScope
	var count, uncertain, active int
	err := tx.QueryRowContext(ctx, `SELECT count(*),count(*) FILTER (WHERE status='unknown'),
count(*) FILTER (WHERE status IN ('queued','running','ready','sending','waiting_task'))`+messages, scope...).Scan(&count, &uncertain, &active)
	if err != nil {
		return err
	}
	if count == 0 {
		return harness.ErrNotFound
	}
	if uncertain > 0 {
		return harness.ErrReceiptConflict
	}
	if active > 0 {
		return harness.ErrBusy
	}
	// The worker claims a message before it loads the current thread and binds
	// the session ID. Keep that handoff fenced as well as already-bound work.
	var claiming bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM harness_channel_threads t JOIN harness_channel_messages m
USING(instance,account,conversation,sender,workspace) WHERE t.instance=? AND t.account=? AND t.session_id=? AND m.session_id='' AND m.delivery_mode='' AND m.status='running')`, scope...).Scan(&claiming); err != nil {
		return err
	}
	if claiming {
		return harness.ErrBusy
	}
	for _, table := range []string{"harness_channel_images", "harness_channel_receipts", "harness_channel_admissions", "harness_channel_runs"} {
		if _, err = tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE (instance,account,id) IN (SELECT instance,account,id`+messages+`)`, scope...); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM harness_channel_confirmations WHERE json_extract(scope,'$[0]')=? AND json_extract(scope,'$[1]')=? AND session_id=?`, scope...); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM harness_channel_threads WHERE instance=? AND account=? AND session_id=?`, scope...); err != nil {
		return err
	}
	// Keep message IDs and final delivery outcomes for transport deduplication
	// and schedule receipts. Erase the conversation data itself.
	if _, err = tx.ExecContext(ctx, `UPDATE harness_channel_messages SET history_deleted=1,text='',reply='',offered_confirmation='',confirmation_sent_ms=0,context='',client_id='',conversation='',sender='',workspace='',created_ms=0`+pluginScope, scope...); err != nil {
		return err
	}
	// A Bot bridge borrows its topic. Keep that evidence even in a cleared
	// message, across retries, unbinding and eviction from the limited history.
	var shared bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM harness_channel_messages WHERE session_id=? AND (history_deleted=0 OR bot_bridged=1)
UNION ALL SELECT 1 FROM harness_channel_threads WHERE session_id=?)`, id, id).Scan(&shared); err != nil || shared {
		return err
	}
	// Check raw references in this transaction: resolving the visible home
	// would hide topics with an unmarked channel row. Unreadable metadata
	// cannot establish exclusive channel ownership either.
	home, err := readHomeTx(ctx, tx)
	if err != nil || home.State != "" || home.MainSessionID == id {
		return err
	}
	for _, past := range home.PastSessions {
		if past.SessionID == id {
			return nil
		}
	}
	// A channel can deliver the result of a separately owned scheduled run.
	var hasSchedules bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='harness_schedule_occurrences')`).Scan(&hasSchedules); err != nil {
		return err
	}
	if !hasSchedules {
		h.releaseLocal = true
		return nil
	}
	return tx.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM harness_schedule_occurrences WHERE session_id=?)`, id).Scan(&h.releaseLocal)
}
