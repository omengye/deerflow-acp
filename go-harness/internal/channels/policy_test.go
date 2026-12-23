package channels

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/channelproto"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/automation"
)

func TestFullAccessAdmissionRevocationAndRestart(t *testing.T) {
	ctx := context.Background()
	var modes []string
	m, i := fixture(t, func(_ context.Context, _, _, _, mode string, bind func(string) error) (automation.Outcome, error) {
		modes = append(modes, mode)
		return automation.Outcome{Status: "completed", Text: "ok"}, bind("session")
	})
	p := &fakeTransport{call: func(_ context.Context, _ string, _, out any) error { return assign(out, map[string]bool{"sent": true}) }}
	accept := func(id, text string) {
		msg := message(id, "alice")
		msg.Text = text
		if err := m.accept(ctx, i, i.auth, i.cfg, channelproto.Batch{Messages: []channelproto.Message{msg}}); err != nil {
			t.Fatal(err)
		}
	}
	process := func() {
		if _, err := m.process(ctx, i, p, i.auth, i.cfg); err != nil {
			t.Fatal(err)
		}
	}
	accept("no-grant", "/permission full")
	process()
	if effectiveApproval(i.cfg, i.auth) != harness.ApprovalAuto {
		t.Fatal("chat self-elevated")
	}
	accept("old", "hello")
	if _, err := m.SetPermissions(ctx, i.id, i.revision, harness.ApprovalFullAccess); err != nil {
		t.Fatal(err)
	}
	process()
	accept("new", "hello")
	process()
	if strings.Join(modes, ",") != "auto,full_access" {
		t.Fatal(modes)
	}
	accept("switch", "/permission auto")
	process()
	accept("switch-back", "/permission full")
	process()
	if !fullAccessAuthorized(i.cfg, i.auth) || effectiveApproval(i.cfg, i.auth) != harness.ApprovalFullAccess {
		t.Fatal("trusted toggle lost")
	}
	reopened, err := New(ctx, m.db, m.run)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	j := reopened.items[i.id]
	if effectiveApproval(j.cfg, j.auth) != harness.ApprovalFullAccess {
		t.Fatal("grant lost on restart")
	}
	changed := j.auth
	changed.Owner = "stranger"
	if effectiveApproval(j.cfg, changed) == harness.ApprovalFullAccess {
		t.Fatal("grant crossed identity")
	}
	accept("revoked-queued", "hello")
	if _, err = m.SetPermissions(ctx, i.id, i.revision, harness.ApprovalAuto); err != nil {
		t.Fatal(err)
	}
	process()
	accept("self-upgrade", "/permission full")
	process()
	if modes[len(modes)-1] != harness.ApprovalAuto || fullAccessAuthorized(i.cfg, i.auth) {
		t.Fatal("revocation failed")
	}
	if _, err = m.SetPermissions(ctx, i.id, i.revision, harness.ApprovalFullAccess); err != nil {
		t.Fatal(err)
	}
	if _, err = m.Configure(ctx, i.id, i.revision, t.TempDir(), nil, false); err != nil {
		t.Fatal(err)
	}
	if i.cfg.FullAccess != nil || i.cfg.Approval != harness.ApprovalAuto {
		t.Fatal("workspace carried grant")
	}
}

func TestScheduleGrantRequiresCurrentDispatchAndWorkspace(t *testing.T) {
	ctx := context.Background()
	m, i := fixture(t, nil)
	if _, err := m.SetPermissions(ctx, i.id, i.revision, harness.ApprovalFullAccess); err != nil {
		t.Fatal(err)
	}
	d := Dispatch{i.id, i.auth.Account, "alice", "alice", i.cfg.Workspace, "message", i.revision}
	source := m.ScheduleSource(d, "session")
	if source.Grant == "" || !m.AuthorizeSchedule(source, true) {
		t.Fatal(source)
	}
	d.Revision--
	if m.ScheduleSource(d, "session").Grant != "" {
		t.Fatal("stale dispatch acquired grant")
	}
	source.Workspace = t.TempDir()
	if m.AuthorizeSchedule(source, true) {
		t.Fatal("cross-workspace grant")
	}
}

func TestChannelConfirmationScopeExpiryDigestAndSingleUse(t *testing.T) {
	ctx := context.Background()
	m, i := fixture(t, nil)
	d := Dispatch{i.id, i.auth.Account, "alice", "alice", i.cfg.Workspace, "msg", i.revision}
	state := harness.ExecutionState{SessionID: "session", RunID: "run", Version: 3}
	p := harness.ExecutionInteraction{ID: "intent", Version: 1, ArgumentsDigest: "digest", ConfigVersion: 2}
	code, err := m.Confirmation(ctx, d, state, p)
	if err != nil {
		t.Fatal(err)
	}
	other := d
	other.Conversation = "another"
	if m.Decide(ctx, other, state, code, harness.AllowOnce) == nil {
		t.Fatal("cross conversation confirmation")
	}
	if err = m.Decide(ctx, d, state, code, harness.AllowOnce); err != nil {
		t.Fatal(err)
	}
	if m.Decide(ctx, d, state, code, harness.AllowOnce) == nil {
		t.Fatal("duplicate confirmation")
	}
	drift := p
	drift.ArgumentsDigest = "changed"
	if _, ready, err := m.TakeDecisions(ctx, d, state, []harness.ExecutionInteraction{drift}); err != nil || ready {
		t.Fatal("digest mismatch allowed", ready, err)
	}
	decisions, ready, err := m.TakeDecisions(ctx, d, state, []harness.ExecutionInteraction{p})
	if err != nil || !ready || decisions[p.ID] != harness.AllowOnce {
		t.Fatal(decisions, ready, err)
	}
	if _, ready, err = m.TakeDecisions(ctx, d, state, []harness.ExecutionInteraction{p}); err != nil || ready {
		t.Fatal("reused approval", ready, err)
	}
	code, err = m.Confirmation(ctx, d, state, p)
	if err != nil {
		t.Fatal(err)
	}
	_, err = m.db.Exec(`UPDATE harness_channel_confirmations SET expires_ms=0 WHERE code=?`, code)
	if err != nil {
		t.Fatal(err)
	}
	if m.Decide(ctx, d, state, code, harness.AllowOnce) == nil {
		t.Fatal("expired code approved")
	}
	d.Revision++
	if _, err = m.Confirmation(ctx, d, state, p); err == nil {
		t.Fatal("stale policy")
	}
}

func TestApprovalShortcutBindsAtAdmissionToDeliveredReview(t *testing.T) {
	for _, plugin := range []string{"wechat", "feishu"} {
		t.Run(plugin, func(t *testing.T) {
			ctx := t.Context()
			m, i := fixture(t, nil)
			i.manifest.ID = plugin
			d := Dispatch{i.id, i.auth.Account, "alice", "alice", i.cfg.Workspace, "question", i.revision}
			p := harness.ExecutionInteraction{ID: "intent", Version: 1, ArgumentsDigest: "digest", ConfigVersion: 1}
			state := harness.ExecutionState{SessionID: "session", RunID: "run", Version: 1, WaitingInputs: []harness.ExecutionInteraction{p}}
			code, err := m.Confirmation(ctx, d, state, p)
			if err != nil {
				t.Fatal(err)
			}
			m.run = func(_ context.Context, _, _, prompt, _ string, bind func(string) error) (automation.Outcome, error) {
				if prompt != "review" {
					t.Fatalf("unexpected prompt %q", prompt)
				}
				return automation.Outcome{Text: "/approve " + code, ConfirmationCode: code, Status: "completed"}, bind(state.SessionID)
			}
			accept := func(id, text, chat, quote string, created int64) {
				t.Helper()
				msg := message(id, "alice")
				msg.Text, msg.Conversation, msg.QuotedText, msg.CreatedMS = text, chat, quote, created
				if err := m.accept(ctx, i, i.auth, i.cfg, channelproto.Batch{Messages: []channelproto.Message{msg}}); err != nil {
					t.Fatal(err)
				}
			}
			check := func(id, want string) {
				t.Helper()
				var got string
				if err := m.db.QueryRow(`SELECT text FROM harness_channel_messages WHERE id=?`, id).Scan(&got); err != nil || got != want {
					t.Fatalf("inbox %s: got %q, want %q (%v)", id, got, want, err)
				}
			}
			now := time.Now().UnixMilli()
			accept("question", "review", "alice", "", now)
			accept("early", "/approve", "alice", "", now)
			transport := &fakeTransport{call: func(_ context.Context, _ string, _, out any) error {
				return assign(out, map[string]bool{"sent": true})
			}}
			if handled, err := m.process(ctx, i, transport, i.auth, i.cfg); err != nil || !handled {
				t.Fatal(handled, err)
			}
			var sent int64
			if err := m.db.QueryRow(`SELECT confirmation_sent_ms FROM harness_channel_messages WHERE id='question' AND status='sent'`).Scan(&sent); err != nil || sent <= 0 {
				t.Fatal(sent, err)
			}
			// A preemptive command stays unbound, including on provider redelivery.
			accept("early", "/approve", "alice", "", sent+1)
			check("early", "/approve")
			accept("delayed", "/deny", "alice", "", sent-1)
			check("delayed", "/deny")
			accept("other-chat", "/approve", "another", "", sent+1)
			check("other-chat", "/approve")
			accept("quoted", "/deny", "alice", "an earlier approval notice", sent+1)
			check("quoted", "/deny")
			accept("yes", "/approve", "alice", "", sent+1)
			accept("no", "  /deny  ", "alice", "", sent+1)
			check("yes", "/approve "+code)
			check("no", "/deny "+code)
			if err := m.Decide(ctx, d, state, code, harness.RejectOnce); err != nil {
				t.Fatal(err)
			}
			accept("after-decision", "/approve", "alice", "", sent+2)
			check("after-decision", "/approve")
			state.Version++
			if err := m.Decide(ctx, d, state, code, harness.AllowOnce); err == nil {
				t.Fatal("a queued approval affected the next checkpoint")
			}
		})
	}
}

func TestApprovalShortcutMigratesExistingInbox(t *testing.T) {
	ctx := t.Context()
	m, i := fixture(t, nil)
	d := Dispatch{i.id, i.auth.Account, "alice", "alice", i.cfg.Workspace, "old", i.revision}
	state := harness.ExecutionState{SessionID: "session", RunID: "run", Version: 1}
	code, err := m.Confirmation(ctx, d, state, harness.ExecutionInteraction{ID: "intent", Version: 1})
	if err != nil {
		t.Fatal(err)
	}
	_, err = m.db.Exec(`ALTER TABLE harness_channel_messages DROP COLUMN offered_confirmation;
ALTER TABLE harness_channel_messages DROP COLUMN confirmation_sent_ms;
INSERT INTO harness_channel_messages(instance,account,id,conversation,sender,context,text,status,client_id,workspace,created_ms)
VALUES(?,?,'old','alice','alice','reply','question','sent','key',?,1)`, d.Instance, d.Account, d.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	upgraded, err := New(ctx, m.db, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer upgraded.Close()
	var offered string
	var sent int64
	if err = m.db.QueryRow(`SELECT offered_confirmation,confirmation_sent_ms FROM harness_channel_messages WHERE id='old'`).Scan(&offered, &sent); err != nil || offered != "" || sent != 0 {
		t.Fatal("old reply acquired a shortcut", offered, sent, err)
	}
	if err = upgraded.Decide(ctx, d, state, code, harness.AllowOnce); err != nil {
		t.Fatal("upgrade invalidated the existing explicit code", err)
	}
}

func TestChannelControlsDuringLongRun(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	began := make(chan struct{})
	finished := make(chan struct{})
	m, i := fixture(t, func(ctx context.Context, _, _, _, _ string, bind func(string) error) (automation.Outcome, error) {
		if err := bind("session"); err != nil {
			return automation.Outcome{}, err
		}
		close(began)
		<-ctx.Done()
		close(finished)
		return automation.Outcome{Text: "stopped", Status: "needs_attention"}, ctx.Err()
	})
	var mu sync.Mutex
	var sent []string
	polls := 0
	i.proc = &fakeTransport{call: func(_ context.Context, op string, in, out any) error {
		mu.Lock()
		defer mu.Unlock()
		if op == "send" {
			sent = append(sent, in.(channelproto.Send).Text)
			return assign(out, map[string]bool{"sent": true})
		}
		polls++
		text := "/status"
		if polls > 1 {
			text = "/stop"
		}
		msg := message(text, "alice")
		msg.Text = text
		return assign(out, channelproto.Batch{Messages: []channelproto.Message{msg}})
	}}
	if err := m.accept(ctx, i, i.auth, i.cfg, channelproto.Batch{Messages: []channelproto.Message{message("work", "alice")}}); err != nil {
		t.Fatal(err)
	}
	if err := m.workerStep(ctx, i); err != nil {
		t.Fatal(err)
	}
	select {
	case <-began:
	case <-time.After(time.Second):
		t.Fatal("no dispatch")
	}
	for range 4 {
		if err := m.workerStep(ctx, i); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("stop blocked behind model")
	}
	m.joinActive(i)
	mu.Lock()
	defer mu.Unlock()
	if len(sent) < 2 || !strings.Contains(sent[0], "正在运行") || !strings.Contains(sent[1], "请求停止") {
		t.Fatal(sent)
	}
	var status string
	if err := m.db.QueryRow(`SELECT status FROM harness_channel_messages WHERE id='work'`).Scan(&status); err != nil || status == "running" {
		t.Fatal(status, err)
	}
}

func TestQueuedApprovalNeverExceedsAdmissionOrCurrentPolicy(t *testing.T) {
	ctx := t.Context()
	var got string
	m, i := fixture(t, func(_ context.Context, _, _, _, mode string, bind func(string) error) (automation.Outcome, error) {
		got = mode
		return automation.Outcome{Status: "completed", Text: "ok"}, bind("session")
	})
	transport := &fakeTransport{call: func(_ context.Context, _ string, _, out any) error {
		return assign(out, map[string]bool{"sent": true})
	}}
	modes := []string{harness.ApprovalAsk, harness.ApprovalAuto, harness.ApprovalFullAccess}
	for a, first := range modes {
		for b, now := range modes {
			if _, err := m.SetPermissions(ctx, i.id, i.revision, first); err != nil {
				t.Fatal(err)
			}
			msg := message(first+"-to-"+now, "alice")
			if err := m.accept(ctx, i, i.auth, i.cfg, channelproto.Batch{Messages: []channelproto.Message{msg}}); err != nil {
				t.Fatal(err)
			}
			if _, err := m.SetPermissions(ctx, i.id, i.revision, now); err != nil {
				t.Fatal(err)
			}
			got = ""
			if handled, err := m.process(ctx, i, transport, i.auth, i.cfg); err != nil || !handled {
				t.Fatal(handled, err)
			}
			if want := modes[min(a, b)]; got != want {
				t.Fatalf("from %s to %s: got %s, want %s", first, now, got, want)
			}
		}
	}
}

func TestChannelApprovalWithoutDesktopGrant(t *testing.T) {
	for _, tc := range []struct{ mode, want string }{
		{"", harness.ApprovalAuto},
		{harness.ApprovalAsk, harness.ApprovalAsk},
		{harness.ApprovalAuto, harness.ApprovalAuto},
		{harness.ApprovalFullAccess, harness.ApprovalAsk},
		{"invalid", harness.ApprovalAsk},
	} {
		if got := effectiveApproval(Config{Approval: tc.mode}, channelproto.Auth{}); got != tc.want {
			t.Errorf("configured %q, got %q, want %q", tc.mode, got, tc.want)
		}
	}
}

func TestChannelSharedModeAndCommandTogglePreserveDesktopGrant(t *testing.T) {
	ctx := t.Context()
	m, i := fixture(t, nil)
	if _, err := m.SetPermissions(ctx, i.id, i.revision, harness.ApprovalAsk); err != nil {
		t.Fatal(err)
	}
	chat := func(mode string) error {
		i.mu.Lock()
		defer i.mu.Unlock()
		return m.setPermissionsLocked(ctx, i, PermissionUpdate{Approval: mode}, false, i.id, "")
	}
	if err := chat(harness.ApprovalAuto); err != nil || effectiveApproval(i.cfg, i.auth) != harness.ApprovalAuto {
		t.Fatal("could not switch from desktop Ask to Auto in chat", err)
	}
	if chat(harness.ApprovalFullAccess) == nil || effectiveApproval(i.cfg, i.auth) != harness.ApprovalAuto {
		t.Fatal("chat changed the mode without a desktop Full Access grant")
	}
	reopened, err := New(ctx, m.db, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if j := reopened.items[i.id]; effectiveApproval(j.cfg, j.auth) != harness.ApprovalAuto {
		t.Fatal("chat mode did not survive restart")
	}
	if _, err := m.SetPermissions(ctx, i.id, i.revision, harness.ApprovalFullAccess); err != nil {
		t.Fatal(err)
	}
	if err := chat(harness.ApprovalAsk); err != nil {
		t.Fatal(err)
	}
	i.manifest.ID = "feishu"
	enabled := true
	if _, err := m.UpdatePermissions(ctx, i.id, i.revision, PermissionUpdate{CommandReview: &enabled}); err != nil || !i.cfg.CommandReview || effectiveApproval(i.cfg, i.auth) != harness.ApprovalAsk {
		t.Fatal("command toggle changed the selected mode", err)
	}
	if err := chat(harness.ApprovalFullAccess); err != nil || effectiveApproval(i.cfg, i.auth) != harness.ApprovalFullAccess {
		t.Fatal("command toggle changed the desktop grant", err)
	}
	x := harness.Session{CWD: i.cfg.Workspace, SessionSelection: harness.SessionSelection{AutomationScope: bindingScope(i)}, ApprovalMode: harness.ApprovalAuto}
	if !bindingAllowsSession(i, x) {
		t.Fatal("current binding not recognized")
	}
	i.auth.Owner = "bob"
	if bindingAllowsSession(i, x) {
		t.Fatal("remembered scope transferred to another user")
	}
}

func TestChannelRechecksPersistedAuthorityBeforeEachEffect(t *testing.T) {
	ctx := t.Context()
	m, i := fixture(t, nil)
	save := func(mode string) {
		t.Helper()
		if _, err := m.SetPermissions(ctx, i.id, i.revision, mode); err != nil {
			t.Fatal(err)
		}
	}
	save(harness.ApprovalFullAccess)
	d := Dispatch{i.id, i.auth.Account, "alice", "alice", i.cfg.Workspace, "message", i.revision}
	source := m.ScheduleSource(d, "session")
	scope, err := m.ApprovalScope(d)
	if err != nil {
		t.Fatal(err)
	}
	x := harness.Session{CWD: i.cfg.Workspace, SessionSelection: harness.SessionSelection{AutomationScope: scope}, ApprovalMode: harness.ApprovalFullAccess}
	check := func(sessionOK, scheduleOK bool) {
		t.Helper()
		tx, err := m.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		for _, test := range []struct {
			name string
			err  error
			ok   bool
		}{
			{"session", CheckScopeTx(ctx, tx, x), sessionOK},
			{"schedule", CheckScheduleTx(ctx, tx, source), scheduleOK},
		} {
			if (test.err == nil) != test.ok || test.err != nil && !errors.Is(test.err, harness.ErrPermissionDenied) {
				t.Fatalf("%s: allowed=%v, err=%v", test.name, test.ok, test.err)
			}
		}
	}
	check(true, true)
	save(harness.ApprovalFullAccess)
	check(true, true)
	save(harness.ApprovalAuto)
	check(false, false)
	x.ApprovalMode = harness.ApprovalAuto
	check(true, false)
	save(harness.ApprovalAsk)
	check(false, false)
	save(harness.ApprovalFullAccess)
	check(true, false) // A revoked schedule grant cannot be revived by a new one.
	i.auth.Owner = "bob"
	if err = m.persist(ctx, i); err != nil {
		t.Fatal(err)
	}
	check(false, false)
}
