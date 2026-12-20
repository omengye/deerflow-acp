package channels

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/channelproto"
	"github.com/omengye/deerflow-acp/go-harness/internal/automation"
)

// Migrated WeChat bindings can have several allowed senders and no single owner.
func legacyWeChatFixture(t *testing.T, run Runner) (*Manager, *instance) {
	t.Helper()
	m, i := receiptFixture(t, run)
	i.auth.Owner = ""
	i.cfg.LegacyAllowed = []string{"alice", "bob"}
	i.manifest.Descriptor.RequiresReplyContext = true
	if err := m.persist(t.Context(), i); err != nil {
		t.Fatal(err)
	}
	return m, i
}

func TestWeChatDedupeAllowlistConversationIsolation(t *testing.T) {
	ctx := t.Context()
	var sessions, prompts []string
	m, i := legacyWeChatFixture(t, func(_ context.Context, session, _, text, _ string, bind func(string) error) (automation.Outcome, error) {
		sessions = append(sessions, session)
		prompts = append(prompts, text)
		if session == "" {
			session = "session-" + text
		}
		return automation.Outcome{Status: "completed", Text: "reply"}, bind(session)
	})
	var sends []channelproto.Send
	p := &fakeTransport{call: func(_ context.Context, op string, in, out any) error {
		if op != "send" {
			t.Fatal(op)
		}
		sends = append(sends, in.(channelproto.Send))
		return assign(out, map[string]bool{"sent": true})
	}}
	first, other, last := message("z", "alice"), message("m", "bob"), message("a", "alice")
	first.Text, other.Text, last.Text = "first", "other", "last"
	first.Context, last.Context = "old", "latest"
	batch := channelproto.Batch{Cursor: "next", Messages: []channelproto.Message{first, other, message("x", "intruder"), last}}
	for range 2 {
		if err := m.accept(ctx, i, i.auth, i.cfg, batch); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.db.Exec("UPDATE harness_channel_messages SET created_ms=1"); err != nil {
		t.Fatal(err)
	}
	for j := 0; j < 4; j++ {
		if handled, err := m.process(ctx, i, p, i.auth, i.cfg); err != nil || handled != (j < 3) {
			t.Fatal(j, handled, err)
		}
	}
	if i.cursor != "next" || len(sends) != 3 || len(sessions) != 3 || sessions[0] != "" || sessions[1] != "" || sessions[2] != "session-first" ||
		prompts[0] != "first" || prompts[1] != "other" || prompts[2] != "last" {
		t.Fatal(i.cursor, len(sends), sessions, prompts)
	}

	// A notification must use the last admitted context, even with tied timestamps
	// and provider IDs in reverse order. A rollback must never lead to a send.
	spec := automation.Spec{Name: "report", Workspace: i.cfg.Workspace, Notify: &automation.NotificationTarget{Channel: i.id, Account: i.auth.Account, Conversation: "alice", Sender: "alice"}}
	occ := automation.Occurrence{ID: "daily", Outcome: automation.Outcome{Status: "completed", Text: "done"}}
	for _, commit := range []bool{false, true} {
		tx, err := m.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err = m.EnqueueNotificationTx(ctx, tx, spec, occ); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if commit {
			err = tx.Commit()
		} else {
			err = tx.Rollback()
		}
		if err != nil {
			t.Fatal(err)
		}
		if handled, err := m.process(ctx, i, p, i.auth, i.cfg); err != nil || handled != commit {
			t.Fatal(commit, handled, err)
		}
	}
	if len(sessions) != 3 || len(sends) != 4 || sends[3].Message.Sender != "alice" || sends[3].Message.Context != "latest" {
		t.Fatal("wrong delivery or model invoked for notification")
	}
}

func TestWeChatIncompletePersistenceFencesOnlyAffectedSender(t *testing.T) {
	for _, state := range []string{"unknown", "running", "sending"} {
		t.Run(state, func(t *testing.T) {
			ctx := t.Context()
			calls := 0
			m, i := legacyWeChatFixture(t, func(context.Context, string, string, string, string, func(string) error) (automation.Outcome, error) {
				calls++
				return automation.Outcome{Status: "completed", Text: "reply"}, nil
			})
			var sent []string
			p := &fakeTransport{call: func(_ context.Context, _ string, in, out any) error {
				sent = append(sent, in.(channelproto.Send).Message.ID)
				return assign(out, map[string]bool{"sent": true})
			}}
			batch := channelproto.Batch{Messages: []channelproto.Message{message("blocked", "alice"), message("later", "alice"), message("other", "bob")}}
			if err := m.accept(ctx, i, i.auth, i.cfg, batch); err != nil {
				t.Fatal(err)
			}
			if _, err := m.db.Exec("UPDATE harness_channel_messages SET status=? WHERE id='blocked'", state); err != nil {
				t.Fatal(err)
			}
			if ok, err := m.process(ctx, i, p, i.auth, i.cfg); err != nil || !ok {
				t.Fatal("other sender blocked", err)
			}
			if ok, err := m.process(ctx, i, p, i.auth, i.cfg); err != nil || ok || calls != 1 || len(sent) != 1 || sent[0] != "other" {
				t.Fatal(calls, sent, err)
			}
			reopened, err := New(ctx, m.db, m.run)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			j := reopened.items[i.id]
			if ok, err := reopened.process(ctx, j, p, j.auth, j.cfg); err != nil || ok {
				t.Fatal("replayed after restart", err)
			}
			if err := reopened.Review(ctx, j.id, "blocked"); err != nil {
				t.Fatal(err)
			}
			if ok, err := reopened.process(ctx, j, p, j.auth, j.cfg); err != nil || !ok || calls != 2 || len(sent) != 2 || sent[1] != "later" {
				t.Fatal(calls, sent, err)
			}
		})
	}
}

func TestWeChatLogoutCancelsActiveRunAndDoesNotSend(t *testing.T) {
	started := make(chan struct{})
	m, i := receiptFixture(t, func(ctx context.Context, _, _, _, _ string, _ func(string) error) (automation.Outcome, error) {
		close(started)
		<-ctx.Done()
		return automation.Outcome{}, ctx.Err()
	})
	var answers atomic.Int32
	i.proc = &fakeTransport{call: func(_ context.Context, op string, in, out any) error {
		if op == "poll" {
			return assign(out, channelproto.Batch{})
		}
		if op == "send" && in.(channelproto.Send).Text != receiptText {
			answers.Add(1)
		}
		return assign(out, map[string]bool{"sent": true})
	}}
	ctx := t.Context()
	if err := m.accept(ctx, i, i.auth, i.cfg, channelproto.Batch{Messages: []channelproto.Message{message("active", "alice")}}); err != nil {
		t.Fatal(err)
	}
	m.Start()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("model did not start")
	}
	if _, err := m.Login(ctx, i.id, "logout", "", ""); err != nil {
		t.Fatal(err)
	}
	var status string
	if err := m.db.QueryRow("SELECT status FROM harness_channel_messages WHERE id='active'").Scan(&status); err != nil || status != "unknown" || answers.Load() != 0 {
		t.Fatal(status, answers.Load(), err)
	}
}

func TestWeChatCredentialEnvelopeRoundTrip(t *testing.T) {
	raw := []byte(`{"bot_token":"private"}`)
	sealed, err := sealCredentials(raw)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := openCredentials(sealed)
	if err != nil || string(decoded) != string(raw) {
		t.Fatal("credential round trip", err)
	}
}
