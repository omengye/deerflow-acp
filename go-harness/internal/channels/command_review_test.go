package channels

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/channelproto"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/automation"
)

func TestCommandReviewPermissionLifecycle(t *testing.T) {
	ctx := t.Context()
	m, i := fixture(t, nil)
	yes, no := true, false
	set := func(v *bool) error {
		_, err := m.UpdatePermissions(ctx, i.id, i.revision, PermissionUpdate{CommandReview: v})
		return err
	}
	if set(&yes) == nil {
		t.Fatal("unsupported plugin enabled")
	}
	i.manifest.ID = "wechat"
	if i.cfg.CommandReview || set(&yes) != nil || !i.cfg.CommandReview {
		t.Fatal("missing opt-in")
	}
	reopened, err := New(ctx, m.db, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	reloaded, err := reopened.get(i.id)
	if err != nil || !reloaded.cfg.CommandReview {
		t.Fatal("opt-in missing after restart", err)
	}
	if set(&no) != nil || i.cfg.CommandReview {
		t.Fatal("cannot revoke")
	}
	if err = m.setPermissionsLocked(ctx, i, PermissionUpdate{Approval: harness.ApprovalAuto, CommandReview: &yes}, false, i.id, ""); err == nil || i.cfg.CommandReview {
		t.Fatal("chat could opt in")
	}
	if err = set(&yes); err != nil {
		t.Fatal(err)
	}
	if _, err = m.Configure(ctx, i.id, i.revision, t.TempDir(), nil, false); err != nil || i.cfg.CommandReview {
		t.Fatal("another workspace inherited opt-in", err)
	}
}

func TestCommandReviewHelpAndModeSwitch(t *testing.T) {
	for _, plugin := range []string{"wechat", "feishu"} {
		t.Run(plugin, func(t *testing.T) {
			ctx := t.Context()
			m, i := fixture(t, nil)
			i.manifest.ID = plugin
			send := func(id, command string) string {
				t.Helper()
				msg := message(id, "alice")
				msg.Text, msg.CreatedMS = command, time.Now().UnixMilli()
				if err := m.accept(ctx, i, i.auth, i.cfg, channelproto.Batch{Messages: []channelproto.Message{msg}}); err != nil {
					t.Fatal(err)
				}
				var reply string
				transport := &fakeTransport{call: func(_ context.Context, _ string, in, out any) error {
					reply = in.(channelproto.Send).Text
					return assign(out, map[string]bool{"sent": true})
				}}
				if handled, err := m.process(ctx, i, transport, i.auth, i.cfg); !handled || err != nil {
					t.Fatal(handled, err)
				}
				return reply
			}
			if text := send("before", "/permission"); !strings.Contains(text, "单次命令审批未开启") {
				t.Fatal(text)
			}
			enabled := true
			if _, err := m.UpdatePermissions(ctx, i.id, i.revision, PermissionUpdate{Approval: harness.ApprovalAsk, CommandReview: &enabled}); err != nil {
				t.Fatal(err)
			}
			if text := send("switch", "/permission auto"); !strings.Contains(text, "已设为 Auto") {
				t.Fatal(text)
			}
			for _, command := range []string{"/permission", "/help"} {
				text := send(command, command)
				for _, want := range []string{"单次命令审批已开启", "/status", "/review 编号", "/approve 确认码", "/deny 确认码"} {
					if !strings.Contains(text, want) {
						t.Fatalf("missing %q in %q", want, text)
					}
				}
			}
			if text := send("no-grant", "/permission full"); !strings.Contains(text, "请先在本机") || i.cfg.Approval != harness.ApprovalAuto {
				t.Fatal(text)
			}
		})
	}
}

func TestCommandReviewStaleOutbox(t *testing.T) {
	for _, change := range []string{"revoked", "expired", "new-policy", "truncated"} {
		t.Run(change, func(t *testing.T) {
			ctx := t.Context()
			m, i := fixture(t, nil)
			i.manifest.ID = "wechat"
			save := func(enabled bool) {
				t.Helper()
				if _, err := m.UpdatePermissions(ctx, i.id, i.revision, PermissionUpdate{CommandReview: &enabled}); err != nil {
					t.Fatal(err)
				}
			}
			save(true)
			d := Dispatch{i.id, i.auth.Account, "alice", "alice", i.cfg.Workspace, "review", i.revision}
			p := harness.ExecutionInteraction{ID: "intent", ToolName: "execute", Version: 1, ConfigVersion: 1, ArgumentsDigest: "args"}
			state := harness.ExecutionState{SessionID: "session", RunID: "run", Version: 3, WaitingInputs: []harness.ExecutionInteraction{p}}
			code, err := m.Confirmation(ctx, d, state, p)
			if err != nil {
				t.Fatal(err)
			}
			msg := message("review", "alice")
			msg.Text = "/review 123456789abc"
			if change == "expired" {
				msg.Text = "/status"
			} else if change == "new-policy" {
				msg.Text = "initial prompt"
			}
			if err = m.accept(ctx, i, i.auth, i.cfg, channelproto.Batch{Messages: []channelproto.Message{msg}}); err != nil {
				t.Fatal(err)
			}
			reply := "original command"
			if change != "truncated" {
				reply += "\n/approve " + code
			}
			if _, err = m.db.Exec(`UPDATE harness_channel_messages SET session_id=?,status='ready',reply=?,offered_confirmation=? WHERE id='review'`, state.SessionID, reply, code); err != nil {
				t.Fatal(err)
			}
			if change == "expired" {
				if _, err = m.db.Exec(`UPDATE harness_channel_confirmations SET expires_ms=0 WHERE code=?`, code); err != nil {
					t.Fatal(err)
				}
			} else if change != "truncated" {
				save(false)
				if change == "new-policy" {
					save(true)
				}
			}
			var sent string
			transport := &fakeTransport{call: func(_ context.Context, _ string, in, out any) error {
				sent = in.(channelproto.Send).Text
				return assign(out, map[string]bool{"sent": true})
			}}
			if handled, err := m.process(ctx, i, transport, i.auth, i.cfg); err != nil || !handled || strings.Contains(sent, "original command") || !strings.Contains(sent, "失效") {
				t.Fatal("sent stale preview", sent, handled, err)
			}
			d.Revision = i.revision
			if m.Decide(ctx, d, state, code, harness.AllowOnce) == nil {
				t.Fatal("stale preview accepted")
			}
		})
	}
}

func TestParallelCommandOffersBindEachDeliveredCode(t *testing.T) {
	ctx := t.Context()
	m, i := fixture(t, nil)
	i.manifest.ID = "feishu"
	enabled := true
	if _, err := m.UpdatePermissions(ctx, i.id, i.revision, PermissionUpdate{CommandReview: &enabled}); err != nil {
		t.Fatal(err)
	}
	d := Dispatch{i.id, i.auth.Account, "alice", "alice", i.cfg.Workspace, "initial", i.revision}
	state := harness.ExecutionState{SessionID: "session", RunID: "run", Version: 3, WaitingInputs: []harness.ExecutionInteraction{
		{ID: "a", ToolName: "execute", Version: 1, ConfigVersion: 1, ArgumentsDigest: "same"},
		{ID: "b", ToolName: "execute", Version: 1, ConfigVersion: 1, ArgumentsDigest: "same"},
	}}
	var codes []string
	for _, p := range state.WaitingInputs {
		code, err := m.Confirmation(ctx, d, state, p)
		if err != nil {
			t.Fatal(err)
		}
		codes = append(codes, code)
	}
	if codes[0] == codes[1] {
		t.Fatal("identical commands shared a code")
	}
	m.run = func(_ context.Context, _, _, _, _ string, bind func(string) error) (automation.Outcome, error) {
		return automation.Outcome{Status: "completed", Text: "/approve " + codes[0] + "\n/approve " + codes[1] + "\n/approve C-UNRELATED",
			ConfirmationCode: strings.Join(codes, " ")}, bind(state.SessionID)
	}
	accept := func(id, text string, ms int64) string {
		t.Helper()
		msg := message(id, "alice")
		msg.Text, msg.CreatedMS = text, ms
		if err := m.accept(ctx, i, i.auth, i.cfg, channelproto.Batch{Messages: []channelproto.Message{msg}}); err != nil {
			t.Fatal(err)
		}
		var stored string
		if err := m.db.QueryRow("SELECT text FROM harness_channel_messages WHERE id=?", id).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		return stored
	}
	accept("initial", "run", time.Now().UnixMilli())
	transport := &fakeTransport{call: func(_ context.Context, _ string, _, out any) error { return assign(out, map[string]bool{"sent": true}) }}
	if handled, err := m.process(ctx, i, transport, i.auth, i.cfg); !handled || err != nil {
		t.Fatal(handled, err)
	}
	var sent int64
	if err := m.db.QueryRow("SELECT confirmation_sent_ms FROM harness_channel_messages WHERE id='initial'").Scan(&sent); err != nil || sent == 0 {
		t.Fatal("batch offer receipt", err)
	}
	if accept("bare", "/approve", sent+1) != "/approve" || accept("unrelated", "/approve C-UNRELATED", sent+1) != "/approve" ||
		accept("prefix", "/approve "+codes[0][:8], sent+1) != "/approve" || accept("earlier", "/approve "+codes[1], sent-1) != "/approve" {
		t.Fatal("bound an absent, partial or premature code")
	}
	for n, decision := range []harness.PermissionDecision{harness.AllowOnce, harness.RejectOnce} {
		cmd := []string{"/approve ", "/deny "}[n] + codes[n]
		if accept(state.WaitingInputs[n].ID, cmd, sent+1) != cmd {
			t.Fatal("missing delivered code", n)
		}
		if err := m.Decide(ctx, d, state, codes[n], decision); err != nil {
			t.Fatal(err)
		}
		got, ready, err := m.TakeDecisions(ctx, d, state, state.WaitingInputs)
		if err != nil || ready != (n == 1) || ready && (got["a"] != harness.AllowOnce || got["b"] != harness.RejectOnce) {
			t.Fatal(got, ready, err)
		}
	}
}

func TestCommandReviewDeliveryAndDecision(t *testing.T) {
	for _, plugin := range []string{"wechat", "feishu"} {
		t.Run(plugin, func(t *testing.T) {
			ctx := t.Context()
			m, i := fixture(t, nil)
			i.manifest.ID = plugin
			d := Dispatch{i.id, i.auth.Account, "alice", "alice", i.cfg.Workspace, "review", i.revision}
			p := harness.ExecutionInteraction{ID: "intent", Version: 1, ArgumentsDigest: "args", ToolName: "bash", ConfigVersion: 1}
			state := harness.ExecutionState{SessionID: "session", RunID: "run", Version: 3, WaitingInputs: []harness.ExecutionInteraction{p}}
			if _, err := m.Confirmation(ctx, d, state, p); err == nil {
				t.Fatal("command approval enabled by default")
			}
			on := true
			if _, err := m.UpdatePermissions(ctx, i.id, i.revision, PermissionUpdate{CommandReview: &on}); err != nil {
				t.Fatal(err)
			}
			d.Revision = i.revision
			x := harness.Session{CWD: d.Workspace, ApprovalMode: harness.ApprovalAuto}
			if m.CommandReviewEnabled(d, x) {
				t.Fatal("session without a matching binding was allowed")
			}
			x.AutomationScope = bindingScope(i)
			if !m.CommandReviewEnabled(d, x) {
				t.Fatal("bound session unavailable")
			}
			code, err := m.Confirmation(ctx, d, state, p)
			if err != nil || !strings.HasPrefix(code, commandCodePrefix) {
				t.Fatal(err, code)
			}
			if m.Decide(ctx, d, state, code, harness.AllowOnce) == nil {
				t.Fatal("undelivered review approved")
			}
			m.run = func(_ context.Context, _, _, prompt, _ string, bind func(string) error) (automation.Outcome, error) {
				if prompt != "/review abc" {
					t.Fatalf("unexpected prompt %s", prompt)
				}
				return automation.Outcome{Status: "completed", Text: "review\n/approve " + code, ConfirmationCode: code}, bind(state.SessionID)
			}
			accept := func(id, text, quote string, ms int64) string {
				t.Helper()
				msg := message(id, "alice")
				msg.Text, msg.QuotedText, msg.CreatedMS = text, quote, ms
				if err := m.accept(ctx, i, i.auth, i.cfg, channelproto.Batch{Messages: []channelproto.Message{msg}}); err != nil {
					t.Fatal(err)
				}
				var got string
				if err := m.db.QueryRow("SELECT text FROM harness_channel_messages WHERE id=?", id).Scan(&got); err != nil {
					t.Fatal(err)
				}
				return got
			}
			now := time.Now().UnixMilli()
			accept("review", "/review abc", "", now)
			full := "/approve " + code
			if accept("early", full, "", now) != "/approve" {
				t.Fatal("queued approval retained premature code")
			}
			transport := &fakeTransport{call: func(_ context.Context, _ string, _, out any) error { return assign(out, map[string]bool{"sent": true}) }}
			if handled, err := m.process(ctx, i, transport, i.auth, i.cfg); !handled || err != nil {
				t.Fatal(handled, err)
			}
			var sent int64
			if err := m.db.QueryRow("SELECT confirmation_sent_ms FROM harness_channel_messages WHERE id='review' AND status='sent'").Scan(&sent); err != nil || sent == 0 {
				t.Fatal(err)
			}
			if accept("bare", "/approve", "", sent+1) != "/approve" || accept("stale", full, "previous", sent-1) != "/approve" || accept("fresh", full, "", sent+1) != full {
				t.Fatal("incorrect inbox binding")
			}
			if _, ready, err := m.TakeDecisions(ctx, d, state, state.WaitingInputs); err != nil || ready {
				t.Fatal("preview alone resumed execution")
			}
			wrong := d
			wrong.Conversation = "different"
			if m.Decide(ctx, wrong, state, code, harness.AllowOnce) == nil {
				t.Fatal("cross-thread approval")
			}
			if err := m.Decide(ctx, d, state, code, harness.AllowOnce); err != nil {
				t.Fatal(err)
			}
			if m.Decide(ctx, d, state, code, harness.RejectOnce) == nil {
				t.Fatal("duplicate decision")
			}
			other := p
			other.ID = "other"
			if _, ready, err := m.TakeDecisions(ctx, d, state, []harness.ExecutionInteraction{p, other}); err != nil || ready {
				t.Fatal("partial set consumed")
			}
			got, ready, err := m.TakeDecisions(ctx, d, state, state.WaitingInputs)
			if err != nil || !ready || got[p.ID] != harness.AllowOnce {
				t.Fatal(got, ready, err)
			}
			if _, ready, err = m.TakeDecisions(ctx, d, state, state.WaitingInputs); err != nil || ready {
				t.Fatal("replayed decision")
			}
			on = false
			if _, err := m.UpdatePermissions(ctx, i.id, i.revision, PermissionUpdate{CommandReview: &on}); err != nil {
				t.Fatal(err)
			}
			if m.CommandReviewEnabled(d, x) {
				t.Fatal("revoked review still enabled")
			}
		})
	}
}
