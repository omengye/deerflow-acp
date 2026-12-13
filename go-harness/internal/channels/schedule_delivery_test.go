package channels

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/channelproto"
	"github.com/omengye/deerflow-acp/go-harness/internal/automation"
)

func enqueueScheduleNotification(t *testing.T, m *Manager, i *instance, occurrence string) {
	t.Helper()
	ctx := context.Background()
	spec := automation.Spec{Name: "日报", Workspace: i.cfg.Workspace, Notify: &automation.NotificationTarget{Channel: i.id, Account: "bot", Conversation: "alice", Sender: "alice"}}
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err = m.EnqueueNotificationTx(ctx, tx, spec, automation.Occurrence{ID: occurrence, Outcome: automation.Outcome{Status: "completed", SessionID: "s", Text: "一切正常"}}); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestScheduledNotificationRateLimitRetriesWithBackoff(t *testing.T) {
	m, i := fixture(t, nil)
	ctx := context.Background()
	enqueueScheduleNotification(t, m, i, "limited")
	id := "schedule-limited"
	var sent []string
	limited := &fakeTransport{call: func(context.Context, string, any, any) error { return channelproto.ErrRateLimited }}
	ok := &fakeTransport{call: func(_ context.Context, op string, in, out any) error {
		sent = append(sent, in.(channelproto.Send).Text)
		return assign(out, map[string]bool{"sent": true})
	}}
	state := func() (status string, attempts int, retryAt int64) {
		t.Helper()
		if err := m.db.QueryRow(`SELECT status,delivery_attempts,retry_at_ms FROM harness_channel_messages WHERE id=?`, id).Scan(&status, &attempts, &retryAt); err != nil {
			t.Fatal(err)
		}
		return
	}
	if _, err := m.process(ctx, i, limited, i.auth, i.cfg); !errors.Is(err, channelproto.ErrRateLimited) {
		t.Fatal(err)
	}
	status, attempts, retryAt := state()
	if status != "ready" || attempts != 1 || retryAt < time.Now().Add(25*time.Second).UnixMilli() {
		t.Fatal("rate-limited push not requeued with backoff", status, attempts, retryAt)
	}
	// Not due yet: the backoff is respected.
	if handled, err := m.process(ctx, i, ok, i.auth, i.cfg); err != nil || handled || len(sent) != 0 {
		t.Fatal("retried before backoff", handled, err, sent)
	}
	for want := 2; want <= maxScheduledDeliveryRetries+1; want++ {
		if _, err := m.db.Exec(`UPDATE harness_channel_messages SET retry_at_ms=0 WHERE id=?`, id); err != nil {
			t.Fatal(err)
		}
		if _, err := m.process(ctx, i, limited, i.auth, i.cfg); !errors.Is(err, channelproto.ErrRateLimited) {
			t.Fatal(err)
		}
		if _, attempts, _ = state(); attempts != want {
			t.Fatal(attempts, want)
		}
	}
	if status, _, _ = state(); status != "rate_limited" {
		t.Fatal("retries are unbounded", status)
	}

	// A push that eventually succeeds is delivered once with the shared text.
	enqueueScheduleNotification(t, m, i, "recovers")
	id = "schedule-recovers"
	if _, err := m.process(ctx, i, limited, i.auth, i.cfg); !errors.Is(err, channelproto.ErrRateLimited) {
		t.Fatal(err)
	}
	if _, err := m.db.Exec(`UPDATE harness_channel_messages SET retry_at_ms=0 WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := m.process(ctx, i, ok, i.auth, i.cfg); err != nil {
		t.Fatal(err)
	}
	if status, _, _ = state(); status != "sent" || len(sent) != 1 || !strings.HasPrefix(sent[0], "定时任务「日报」已完成") || strings.Contains(sent[0], "会话") {
		t.Fatal(status, sent)
	}
}

func TestAmbiguousScheduledNotificationDoesNotFenceConversation(t *testing.T) {
	runs := 0
	m, i := fixture(t, func(_ context.Context, _, _, _, _ string, bind func(string) error) (automation.Outcome, error) {
		runs++
		if err := bind("session"); err != nil {
			return automation.Outcome{}, err
		}
		return automation.Outcome{Status: "completed", Text: "reply"}, nil
	})
	ctx := context.Background()
	enqueueScheduleNotification(t, m, i, "lost")
	lost := &fakeTransport{call: func(context.Context, string, any, any) error { return errors.New("connection lost") }}
	ok := &fakeTransport{call: func(_ context.Context, _ string, _, out any) error { return assign(out, map[string]bool{"sent": true}) }}
	if _, err := m.process(ctx, i, lost, i.auth, i.cfg); err == nil {
		t.Fatal("lost send not reported")
	}
	waitMessageState(t, m, "schedule-lost", "unknown")
	if err := m.accept(ctx, i, i.auth, i.cfg, channelproto.Batch{Messages: []channelproto.Message{message("next", "alice")}}); err != nil {
		t.Fatal(err)
	}
	if handled, err := m.process(ctx, i, ok, i.auth, i.cfg); err != nil || !handled || runs != 1 {
		t.Fatal("ambiguous scheduled push fenced the user's next message", handled, err, runs)
	}
	waitMessageState(t, m, "next", "sent")
	// An ambiguous reply to the user's own message still fences the chat.
	if _, err := m.db.Exec(`UPDATE harness_channel_messages SET status='unknown' WHERE id='next'`); err != nil {
		t.Fatal(err)
	}
	if err := m.accept(ctx, i, i.auth, i.cfg, channelproto.Batch{Messages: []channelproto.Message{message("after", "alice")}}); err != nil {
		t.Fatal(err)
	}
	if handled, err := m.process(ctx, i, ok, i.auth, i.cfg); err != nil || handled || runs != 1 {
		t.Fatal("user reply fence removed", handled, err, runs)
	}
}
