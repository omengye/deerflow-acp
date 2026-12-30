package runtime

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

// BotChannelBinding links one authenticated, paired private channel owner to
// the single-user Bot home so desktop and IM share the current Bot topic.
type BotChannelBinding struct {
	Instance      string `json:"instance"`
	Account       string `json:"account"`
	Sender        string `json:"sender"`
	Enabled       bool   `json:"enabled"`
	PushApprovals bool   `json:"push_approvals"`
	PushFailures  bool   `json:"push_failures"`
	AllowNewTopic bool   `json:"allow_new_topic"`
	UpdatedAt     string `json:"updated_at"`
}

func migratePersonalChannels(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS harness_bot_channel_bindings(
 instance TEXT NOT NULL,
 account TEXT NOT NULL,
 sender TEXT NOT NULL,
 enabled INTEGER NOT NULL DEFAULT 1,
 push_approvals INTEGER NOT NULL DEFAULT 1,
 push_failures INTEGER NOT NULL DEFAULT 1,
 allow_new_topic INTEGER NOT NULL DEFAULT 1,
 updated_at TEXT NOT NULL,
 PRIMARY KEY(instance, account, sender)
);`)
	return err
}

func (s *Store) ListBotChannelBindings(ctx context.Context) ([]BotChannelBinding, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT instance,account,sender,enabled,push_approvals,push_failures,allow_new_topic,updated_at
 FROM harness_bot_channel_bindings ORDER BY instance,account,sender`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []BotChannelBinding{}
	for rows.Next() {
		var b BotChannelBinding
		if err := rows.Scan(&b.Instance, &b.Account, &b.Sender, &b.Enabled, &b.PushApprovals, &b.PushFailures, &b.AllowNewTopic, &b.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func (s *Store) BotChannelBindingFor(ctx context.Context, instance, account, sender string) (BotChannelBinding, bool, error) {
	if instance == "" || account == "" || sender == "" {
		return BotChannelBinding{}, false, nil
	}
	var b BotChannelBinding
	err := s.db.QueryRowContext(ctx, `SELECT instance,account,sender,enabled,push_approvals,push_failures,allow_new_topic,updated_at
 FROM harness_bot_channel_bindings WHERE instance=? AND account=? AND sender=?`, instance, account, sender).
		Scan(&b.Instance, &b.Account, &b.Sender, &b.Enabled, &b.PushApprovals, &b.PushFailures, &b.AllowNewTopic, &b.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return BotChannelBinding{}, false, nil
	}
	if err != nil {
		return BotChannelBinding{}, false, err
	}
	return b, true, nil
}

// UpsertBotChannelBinding saves a channel-to-Bot binding after checking
// expectedHomeRevision when expectedHomeRevision >= 0.
func (s *Store) UpsertBotChannelBinding(ctx context.Context, b BotChannelBinding, expectedHomeRevision int64) (BotChannelBinding, error) {
	b.Instance = strings.TrimSpace(b.Instance)
	b.Account = strings.TrimSpace(b.Account)
	b.Sender = strings.TrimSpace(b.Sender)
	if b.Instance == "" || b.Account == "" || b.Sender == "" {
		return BotChannelBinding{}, harness.ErrInvalidInput
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return BotChannelBinding{}, err
	}
	defer tx.Rollback()
	if expectedHomeRevision >= 0 {
		home, err := readHomeTx(ctx, tx)
		if err != nil {
			return BotChannelBinding{}, err
		}
		if home.Revision != expectedHomeRevision {
			return BotChannelBinding{}, ErrHomeChanged
		}
	}
	b.UpdatedAt = timestamp()
	_, err = tx.ExecContext(ctx, `INSERT INTO harness_bot_channel_bindings(instance,account,sender,enabled,push_approvals,push_failures,allow_new_topic,updated_at)
 VALUES(?,?,?,?,?,?,?,?)
 ON CONFLICT(instance,account,sender) DO UPDATE SET
 enabled=excluded.enabled,push_approvals=excluded.push_approvals,push_failures=excluded.push_failures,
 allow_new_topic=excluded.allow_new_topic,updated_at=excluded.updated_at`,
		b.Instance, b.Account, b.Sender, b.Enabled, b.PushApprovals, b.PushFailures, b.AllowNewTopic, b.UpdatedAt)
	if err != nil {
		return BotChannelBinding{}, err
	}
	return b, tx.Commit()
}

func (s *Store) DeleteBotChannelBinding(ctx context.Context, instance, account, sender string, expectedHomeRevision int64) error {
	instance = strings.TrimSpace(instance)
	if instance == "" {
		return harness.ErrInvalidInput
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if expectedHomeRevision >= 0 {
		home, err := readHomeTx(ctx, tx)
		if err != nil {
			return err
		}
		if home.Revision != expectedHomeRevision {
			return ErrHomeChanged
		}
	}
	if account != "" && sender != "" {
		_, err = tx.ExecContext(ctx, `DELETE FROM harness_bot_channel_bindings WHERE instance=? AND account=? AND sender=?`, instance, account, sender)
	} else {
		_, err = tx.ExecContext(ctx, `DELETE FROM harness_bot_channel_bindings WHERE instance=?`, instance)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}
