package channels

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/channelproto"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/automation"
)

func feishuFixture(t *testing.T) (*Manager, *instance) {
	t.Helper()
	m, i := fixture(t, nil)
	i.manifest = Manifest{ID: "feishu", Descriptor: channelproto.FeishuDescriptor()}
	if err := m.persist(t.Context(), i); err != nil {
		t.Fatal(err)
	}
	return m, i
}

func TestFeishuBindingBoundaryAndReplayedPair(t *testing.T) {
	ctx := t.Context()
	m, i := feishuFixture(t)
	i.auth.Owner = ""
	i.cfg.ActiveSinceMS = 100
	i.newPairCode()
	oldCode := i.pairCode
	reply, err := m.RefreshPair(ctx, i.id)
	if err != nil || i.pairCode == oldCode || reply.(map[string]any)["expires_in"] != 180 {
		t.Fatal("failed to replace local challenge", err)
	}
	pair := message("pair", "alice")
	pair.Text, pair.CreatedMS = "/pair "+i.pairCode, 110
	for _, variant := range []string{"stale", "expired-code", "quote", "unsupported", "group"} {
		msg := pair
		switch variant {
		case "stale":
			msg.CreatedMS = 99
		case "expired-code":
			msg.Text = "/pair " + oldCode
		case "quote":
			msg.QuotedText = "quoted"
		case "unsupported":
			msg.Unsupported = true
		case "group":
			msg.Group = true
		}
		if err := m.accept(ctx, i, i.auth, i.cfg, channelproto.Batch{Messages: []channelproto.Message{msg}}); err != nil || i.auth.Owner != "" {
			t.Fatal(variant, err)
		}
	}
	old := message("old", "alice")
	old.CreatedMS = 101
	valid := message("valid", "alice")
	valid.CreatedMS = 115
	batch := channelproto.Batch{Messages: []channelproto.Message{pair, old, valid}, Cursor: "committed"}
	if err := m.accept(ctx, i, i.auth, i.cfg, batch); err != nil {
		t.Fatal(err)
	}
	after, err := New(ctx, m.db, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer after.Close()
	j := after.items[i.id]
	if j.auth.Owner != "alice" || j.cfg.ActiveSinceMS <= old.CreatedMS || j.cursor != batch.Cursor {
		t.Fatal("binding and cursor did not survive restart")
	}
	if _, err := after.RefreshPair(ctx, j.id); err == nil {
		t.Fatal("renewed an already bound account")
	}
	if err := after.accept(ctx, j, j.auth, j.cfg, batch); err != nil {
		t.Fatal(err)
	}
	var count, receipts int
	if err := m.db.QueryRow(`SELECT count(*),(SELECT count(*) FROM harness_channel_receipts) FROM harness_channel_messages`).Scan(&count, &receipts); err != nil || count != 1 || receipts != 1 {
		t.Fatal("only the fresh prompt can be admitted and receipted", count, receipts, err)
	}
}

func TestFeishuActiveAccountReservation(t *testing.T) {
	m, i := feishuFixture(t)
	i.cfg.Enabled = false
	j := &instance{id: "second", revision: i.revision, auth: i.auth, cfg: i.cfg, manifest: i.manifest}
	m.items[j.id] = j
	for _, item := range []*instance{i, j} {
		if err := m.persist(t.Context(), item); err != nil {
			t.Fatal(err)
		}
	}
	// Each login/configure has its own per-instance lock. Simultaneous enables
	// must acquire the account reservation atomically across both instances.
	type attempt struct {
		i   *instance
		err error
	}
	results := make(chan attempt, 2)
	start := make(chan struct{})
	for _, item := range []*instance{i, j} {
		go func() {
			<-start
			_, err := m.Configure(t.Context(), item.id, 1, item.cfg.Workspace, nil, true)
			results <- attempt{item, err}
		}()
	}
	close(start)
	winner, other := <-results, <-results
	if winner.err != nil {
		winner, other = other, winner
	}
	if winner.err != nil || other.err == nil || !strings.Contains(other.err.Error(), "另一个渠道") {
		t.Fatalf("reservation result %v, %v", winner.err, other.err)
	}
	if _, err := m.Configure(t.Context(), winner.i.id, 2, winner.i.cfg.Workspace, nil, false); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Configure(t.Context(), other.i.id, 1, other.i.cfg.Workspace, nil, true); err != nil {
		t.Fatal("disabled receiver did not release account", err)
	}
}

func TestFeishuNextPollAcknowledgesDurableBatch(t *testing.T) {
	m, i := feishuFixture(t)
	msg := message("a", "alice")
	msg.CreatedMS = 10
	verified := make(chan struct{})
	startPollFixture(m, i, func(ctx context.Context, req channelproto.Poll, out any) error {
		if req.Cursor == "" {
			return assign(out, channelproto.Batch{Messages: []channelproto.Message{msg}, Cursor: "batch-1"})
		}
		var durable string
		if err := m.db.QueryRowContext(ctx, `SELECT c.cursor FROM harness_channels c JOIN harness_channel_messages m ON c.id=m.instance WHERE m.id='a'`).Scan(&durable); err != nil || durable != req.Cursor {
			t.Error("uncommitted batch acknowledged", durable, req.Cursor, err)
		}
		close(verified)
		<-ctx.Done()
		return ctx.Err()
	})
	i.mu.Lock()
	m.startPollerLocked(t.Context(), i)
	i.mu.Unlock()
	defer m.stopPoller(i)
	waitChannel(t, verified, "next Feishu poll with committed batch")
}

func TestFeishuFailedCommitAndRedelivery(t *testing.T) {
	ctx := t.Context()
	m, i := feishuFixture(t)
	msg := message("a", "alice")
	msg.CreatedMS = 1
	batch := channelproto.Batch{Messages: []channelproto.Message{msg}, Cursor: "commit-1"}
	if _, err := m.db.ExecContext(ctx, `CREATE TRIGGER fail_cursor BEFORE UPDATE OF cursor ON harness_channels BEGIN SELECT RAISE(ABORT,'injected commit failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := m.accept(ctx, i, i.auth, i.cfg, batch); err == nil || i.cursor != "" {
		t.Fatal("failed commit advanced cursor", err, i.cursor)
	}
	var count int
	if err := m.db.QueryRowContext(ctx, `SELECT count(*) FROM harness_channel_messages`).Scan(&count); err != nil || count != 0 {
		t.Fatal("partial batch survived", err, count)
	}
	if _, err := m.db.ExecContext(ctx, `DROP TRIGGER fail_cursor`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		fresh, err := New(ctx, m.db, nil)
		if err != nil {
			t.Fatal(err)
		}
		j := fresh.items[i.id]
		err = fresh.accept(ctx, j, j.auth, j.cfg, batch)
		fresh.Close()
		if err != nil || j.cursor != batch.Cursor {
			t.Fatal("failed redelivery", err, j.cursor)
		}
	}
	if err := m.db.QueryRowContext(ctx, `SELECT count(*) FROM harness_channel_messages`).Scan(&count); err != nil || count != 1 {
		t.Fatal("redelivery duplicated task", err, count)
	}
}

func TestFeishuScheduledReplyUsesSourceMessage(t *testing.T) {
	ctx := t.Context()
	m, i := feishuFixture(t)
	a, b := message("a", "alice"), message("b", "alice")
	a.CreatedMS, a.Context = 1, "context-a"
	b.CreatedMS, b.Context = 2, "context-b"
	deleted := message("deleted", "alice")
	deleted.CreatedMS, deleted.Context = 3, "context-deleted"
	if err := m.accept(ctx, i, i.auth, i.cfg, channelproto.Batch{Messages: []channelproto.Message{a, b, deleted}}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.db.ExecContext(ctx, `UPDATE harness_channel_messages SET history_deleted=1 WHERE id='deleted'`); err != nil {
		t.Fatal(err)
	}
	enqueuePull(t, m, i.id, i.cfg.Workspace, "external")
	if _, err := m.db.ExecContext(ctx, `UPDATE harness_channel_messages SET conversation='alice' WHERE delivery_mode='pull'`); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ id, context, state string }{
		{"a", a.Context, "ready"}, {"b", b.Context, "ready"},
		{"missing", "", "reply_unavailable"}, {"deleted", "", "reply_unavailable"},
		{"schedule-external", "", "reply_unavailable"},
	} {
		tx, err := m.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		spec := automation.Spec{Workspace: i.cfg.Workspace, Notify: &automation.NotificationTarget{Channel: i.id, Account: i.auth.Account, Sender: "alice", Conversation: "alice", ReplyTo: test.id}}
		if err = m.EnqueueNotificationTx(ctx, tx, spec, automation.Occurrence{ID: test.id}); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err = tx.Commit(); err != nil {
			t.Fatal(err)
		}
		var context, state string
		if err := m.db.QueryRow(`SELECT context,status FROM harness_channel_messages WHERE id=?`, "schedule-"+test.id).Scan(&context, &state); err != nil || state != test.state || context != test.context {
			t.Fatal(context, state, err)
		}
	}
	if _, err := m.db.ExecContext(ctx, `UPDATE harness_channel_messages SET status='sent' WHERE status IN ('queued','ready')`); err != nil {
		t.Fatal(err)
	}
	followup := message("new", "alice")
	followup.CreatedMS, followup.Unsupported = 4, true
	if err := m.accept(ctx, i, i.auth, i.cfg, channelproto.Batch{Messages: []channelproto.Message{followup}}); err != nil {
		t.Fatal(err)
	}
	p := &fakeTransport{call: func(_ context.Context, op string, in, out any) error {
		if op != "send" || in.(channelproto.Send).Message.ID != "new" {
			return errors.New("unexpected scheduled reply or blocked follow-up")
		}
		return assign(out, map[string]bool{"sent": true})
	}}
	if handled, err := m.process(ctx, i, p, i.auth, i.cfg); err != nil || !handled {
		t.Fatal("missing schedule source blocked next message", err)
	}
	waitMessageState(t, m, followup.ID, "sent")
}

func TestFeishuUnsupportedInputGuidance(t *testing.T) {
	ctx := t.Context()
	m, i := feishuFixture(t)
	for _, tc := range []struct {
		id, text    string
		unsupported bool
	}{
		{"attachment", "", true}, {"incomplete-quote", "", true}, {"long", strings.Repeat("字", 6000), false},
	} {
		msg := message(tc.id, "alice")
		msg.CreatedMS, msg.Text, msg.Unsupported = 1, tc.text, tc.unsupported
		if err := m.accept(ctx, i, i.auth, i.cfg, channelproto.Batch{Messages: []channelproto.Message{msg}}); err != nil {
			t.Fatal(err)
		}
		var state, reply, body string
		err := m.db.QueryRowContext(ctx, `SELECT status,reply,text FROM harness_channel_messages WHERE id=?`, tc.id).Scan(&state, &reply, &body)
		if err != nil || state != "ready" || body != "" || !strings.Contains(reply, "粘贴完整原文") || !strings.Contains(reply, "桌面端提交") || !strings.Contains(reply, "16 KiB") {
			t.Fatal(tc.id, state, reply, err)
		}
	}
}

func TestFeishuScheduledDeliveryBlockedByBindingChange(t *testing.T) {
	for _, change := range []string{"disabled", "signed out", "different app", "different owner", "different workspace", "workspace round trip", "replaced grant"} {
		t.Run(change, func(t *testing.T) {
			ctx := t.Context()
			m, i := feishuFixture(t)
			workspace := i.cfg.Workspace
			i.cfg.ActiveSinceMS = 1
			i.cfg.Approval = harness.ApprovalFullAccess
			i.cfg.FullAccess = &FullAccessGrant{Account: i.auth.Account, Owner: i.auth.Owner, Workspace: workspace, ID: "7"}
			if err := m.persist(ctx, i); err != nil {
				t.Fatal(err)
			}
			msg := message("origin", "alice")
			msg.CreatedMS = 10
			if err := m.accept(ctx, i, i.auth, i.cfg, channelproto.Batch{Messages: []channelproto.Message{msg}}); err != nil {
				t.Fatal(err)
			}
			at := time.Now().Add(time.Hour)
			spec := automation.Spec{Name: "private schedule", Prompt: "private prompt", Kind: "once", At: at, Workspace: workspace,
				Notify: &automation.NotificationTarget{Channel: i.id, Account: "bot", Conversation: "alice", Sender: "alice", ReplyTo: msg.ID}}
			if change == "replaced grant" {
				spec.Source = &automation.Source{Kind: i.id, Account: "bot", Sender: "alice", Workspace: workspace, MessageID: msg.ID, Grant: "7"}
			}
			result := automation.Outcome{SessionID: "result-session", Status: "completed", Text: "private result", Attachments: []harness.AssetRef{{SHA256: "private-image"}}}
			scheduler, err := automation.New(ctx, m.db, func(context.Context, automation.Spec, func(string) error) (automation.Outcome, error) {
				return result, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			scheduler.NotifyTx = m.EnqueueNotificationTx
			job, err := scheduler.Create(ctx, spec)
			if err != nil {
				t.Fatal(err)
			}
			switch change {
			case "disabled":
				_, err = m.Configure(ctx, i.id, i.revision, workspace, nil, false)
			case "signed out":
				_, err = m.Login(ctx, i.id, "logout", "", "")
			case "different app":
				i.auth.Account = "new-app"
				err = m.persist(ctx, i)
			case "different owner":
				i.auth.Owner = "another-person"
				err = m.persist(ctx, i)
			case "different workspace", "workspace round trip":
				_, err = m.Configure(ctx, i.id, i.revision, t.TempDir(), nil, true)
				if err == nil && change == "workspace round trip" {
					_, err = m.Configure(ctx, i.id, i.revision, workspace, nil, true)
				}
			case "replaced grant":
				i.cfg.FullAccess.ID = "replacement"
				err = m.persist(ctx, i)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err = scheduler.Tick(ctx, at.Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			history, err := scheduler.History(ctx, job.Spec.ID)
			if err != nil || len(history) != 1 || history[0].Outcome.Status != "completed" || history[0].Outcome.Text != "private result" {
				t.Fatal("delivery altered task result", history, err)
			}
			occID := history[0].ID
			var state, account, sender, conversation, cwd, session, privateContent string
			err = m.db.QueryRowContext(ctx, `SELECT status,account,sender,conversation,workspace,session_id,text||reply||context||client_id FROM harness_channel_messages WHERE instance=? AND id=?`, i.id, "schedule-"+occID).Scan(&state, &account, &sender, &conversation, &cwd, &session, &privateContent)
			if err != nil || state != "blocked" || account != "bot" || sender != "alice" || conversation != "alice" || cwd != workspace || session != "result-session" || privateContent != "" {
				t.Fatal("incorrect notification audit", state, account, sender, conversation, cwd, session, privateContent, err)
			}
			var images int
			if err = m.db.QueryRowContext(ctx, `SELECT count(*) FROM harness_channel_images WHERE instance=? AND id=?`, i.id, "schedule-"+occID).Scan(&images); err != nil || images != 0 {
				t.Fatal("blocked delivery retained images", images, err)
			}
		})
	}
}

func TestFeishuCredentialRotationPreservesBoundWork(t *testing.T) {
	ctx := t.Context()
	m, i := feishuFixture(t)
	// Keep workers stopped so the test can inspect the admitted queue.
	i.cfg.Enabled = false
	msg := message("question", "alice")
	msg.CreatedMS = 1
	if err := m.accept(ctx, i, i.auth, i.cfg, channelproto.Batch{Messages: []channelproto.Message{msg}, Cursor: "already-committed"}); err != nil {
		t.Fatal(err)
	}
	account := i.auth.Account
	m.start = func(context.Context, Manifest) (transport, channelproto.Descriptor, error) {
		p := &fakeTransport{call: func(_ context.Context, method string, _, out any) error {
			if method != "login.start" {
				return errors.New("unexpected call")
			}
			return assign(out, channelproto.Login{State: "confirmed", Auth: &channelproto.Auth{Account: account, Secret: []byte(`{"credential":"new"}`)}})
		}}
		return p, channelproto.FeishuDescriptor(), nil
	}
	login := func() string {
		t.Helper()
		result, err := m.LoginWithFields(ctx, i.id, "login.start", "", "", map[string]string{"app_id": account, "app_secret": "secret"})
		if err != nil {
			t.Fatal(err)
		}
		return result.(map[string]any)["state"].(string)
	}
	if login() != "confirmed" || i.auth.Owner != "alice" || i.cursor != "already-committed" {
		t.Fatal("same app rotation lost binding or cursor")
	}
	waitMessageState(t, m, msg.ID, "queued")
	account = "another-app"
	if login() != "binding_required" || i.auth.Owner != "" || i.cursor != "" || i.cfg.ActiveSinceMS <= msg.CreatedMS {
		t.Fatal("new application inherited old binding")
	}
	waitMessageState(t, m, msg.ID, "unknown")
}

func TestFeishuDefiniteSendFailureAndAmbiguity(t *testing.T) {
	for _, test := range []struct {
		problem error
		want    string
	}{
		{channelproto.ErrPermissionDenied, "permission_denied"},
		{channelproto.ErrReplyUnavailable, "reply_unavailable"},
		{channelproto.ErrRateLimited, "rate_limited"},
		{channelproto.ErrInvalidCredentials, "invalid_credentials"},
		{channelproto.ErrSendRejected, "send_rejected"},
		{errors.New("connection lost"), "unknown"},
	} {
		t.Run(test.want, func(t *testing.T) {
			m, i := feishuFixture(t)
			msg := message("a", "alice")
			msg.CreatedMS, msg.Unsupported = 1, true
			if err := m.accept(t.Context(), i, i.auth, i.cfg, channelproto.Batch{Messages: []channelproto.Message{msg}}); err != nil {
				t.Fatal(err)
			}
			p := &fakeTransport{call: func(context.Context, string, any, any) error { return test.problem }}
			if _, err := m.process(t.Context(), i, p, i.auth, i.cfg); !errors.Is(err, test.problem) {
				t.Fatal(err)
			}
			waitMessageState(t, m, msg.ID, test.want)
		})
	}
}

func TestBundledFeishuRegistrationAndPin(t *testing.T) {
	m, _ := fixture(t, nil)
	dir := t.TempDir()
	binary := filepath.Join(dir, "deerflow-channel-feishu")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	if err := os.WriteFile(binary, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := m.ensureBundledIn(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	i := m.items["feishu"]
	if i == nil || i.cfg.Enabled || i.proc != nil || !i.manifest.Descriptor.IndependentPoll || m.items["wechat"] != nil {
		t.Fatal("unexpected bundled registrations")
	}
	pin := i.manifest.SHA256
	if err := os.WriteFile(binary, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := m.ensureBundledIn(t.Context(), dir); err != nil || m.items[i.id].manifest.SHA256 != pin || i.manifest.Validate() == nil {
		t.Fatal("registration implicitly trusted replacement", err)
	}
}

func TestFeishuDisableReenablePreservesScheduledDelivery(t *testing.T) {
	ctx := t.Context()
	m, i := feishuFixture(t)
	workspace := i.cfg.Workspace
	i.cfg.ActiveSinceMS = 1
	i.cfg.BindingEpoch = 1
	i.cfg.Approval = harness.ApprovalFullAccess
	i.cfg.FullAccess = &FullAccessGrant{Account: i.auth.Account, Owner: i.auth.Owner, Workspace: workspace, ID: "7"}
	if err := m.persist(ctx, i); err != nil {
		t.Fatal(err)
	}
	msg := message("origin", "alice")
	msg.CreatedMS = 10
	if err := m.accept(ctx, i, i.auth, i.cfg, channelproto.Batch{Messages: []channelproto.Message{msg}}); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(time.Hour)
	spec := automation.Spec{
		Name: "survives toggle", Prompt: "prompt", Kind: "once", At: at, Workspace: workspace,
		Notify: &automation.NotificationTarget{Channel: i.id, Account: i.auth.Account, Conversation: "alice", Sender: "alice", ReplyTo: msg.ID},
	}
	scheduler, err := automation.New(ctx, m.db, func(context.Context, automation.Spec, func(string) error) (automation.Outcome, error) {
		return automation.Outcome{SessionID: "sess", Status: "completed", Text: "ok"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	scheduler.NotifyTx = m.EnqueueNotificationTx
	job, err := scheduler.Create(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = m.Configure(ctx, i.id, i.revision, workspace, nil, false); err != nil {
		t.Fatal(err)
	}
	if _, err = m.Configure(ctx, i.id, i.revision, workspace, nil, true); err != nil {
		t.Fatal(err)
	}
	if err = scheduler.Tick(ctx, at.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	history, err := scheduler.History(ctx, job.Spec.ID)
	if err != nil || len(history) != 1 {
		t.Fatalf("history=%+v err=%v", history, err)
	}
	var status string
	if err = m.db.QueryRowContext(ctx, `SELECT status FROM harness_channel_messages WHERE instance=? AND id=?`, i.id, "schedule-"+history[0].ID).Scan(&status); err != nil || status != "ready" {
		t.Fatalf("toggle broke scheduled delivery: status=%q err=%v", status, err)
	}
}

func TestFeishuClockSkewCalibrationAllowsPairAndMessages(t *testing.T) {
	ctx := t.Context()
	m, i := feishuFixture(t)
	i.auth = channelproto.Auth{}
	i.cfg.Enabled = false
	if err := m.persist(ctx, i); err != nil {
		t.Fatal(err)
	}
	// Enabling before login stamps ActiveSinceMS from uncalibrated local clock.
	if _, err := m.Configure(ctx, i.id, i.revision, i.cfg.Workspace, nil, true); err != nil {
		t.Fatal(err)
	}
	serverNow := time.Now().Add(-5 * time.Minute).UnixMilli()
	m.start = func(context.Context, Manifest) (transport, channelproto.Descriptor, error) {
		p := &fakeTransport{call: func(_ context.Context, method string, _, out any) error {
			if method != "login.start" {
				return errors.New("unexpected method")
			}
			return assign(out, channelproto.Login{
				State:        "confirmed",
				Auth:         &channelproto.Auth{Account: "cli_skew", Secret: []byte(`{"app_id":"cli_skew","app_secret":"sec"}`)},
				ServerTimeMS: serverNow,
			})
		}}
		return p, channelproto.FeishuDescriptor(), nil
	}
	if _, err := m.LoginWithFields(ctx, i.id, "login.start", "", "", map[string]string{"app_id": "cli_skew", "app_secret": "sec"}); err != nil {
		t.Fatal(err)
	}
	if i.cfg.ActiveSinceMS > serverNow+1000 {
		t.Fatalf("ActiveSinceMS not calibrated to server time: active=%d server=%d", i.cfg.ActiveSinceMS, serverNow)
	}
	pair := message("pair-skew", "alice")
	pair.Text = "/pair " + i.pairCode
	pair.CreatedMS = serverNow + 100
	prompt := message("prompt-skew", "alice")
	prompt.Text = "hello after skew"
	prompt.CreatedMS = serverNow + 200
	if err := m.accept(ctx, i, i.auth, i.cfg, channelproto.Batch{Messages: []channelproto.Message{pair, prompt}}); err != nil {
		t.Fatal(err)
	}
	if i.auth.Owner != "alice" {
		t.Fatalf("pair failed under clock skew: owner=%q", i.auth.Owner)
	}
	waitMessageState(t, m, prompt.ID, "queued")
}
