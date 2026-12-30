package channels

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/channelproto"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	hr "github.com/omengye/deerflow-acp/go-harness/internal/runtime"
)

func TestDeleteChannelSessionPurgesOnlyTheSelectedHistory(t *testing.T) {
	ctx := t.Context()
	m, i := fixture(t, nil)
	store, err := hr.NewStore(ctx, m.db)
	if err != nil {
		t.Fatal(err)
	}
	service := hr.NewService(store, nil, "model")
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := m.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO harness_sessions(id,cwd,title,mode,model,created_at,updated_at) VALUES('s','workspace','title','default','fixture','2026-01-01','2026-01-01')`)
	add := func(instance, account, msg, session string) {
		t.Helper()
		exec(`INSERT INTO harness_channel_messages(instance,account,id,conversation,sender,context,text,status,reply,session_id,client_id,workspace,created_ms)
VALUES(?,?,?,'chat','alice','token','private prompt','sent','private reply',?,'key','workspace',1)`, instance, account, msg, session)
	}
	add(i.id, "bot", "msg", "s")
	add(i.id, "bot2", "msg", "s")
	add("another", "bot", "msg", "s")
	add(i.id, "bot", "old", "history-only")
	exec(`INSERT INTO harness_channel_threads VALUES('test','bot','chat','alice','workspace','s');
INSERT INTO harness_channel_admissions VALUES('test','bot','msg','global'),('test','bot2','msg','global')`)
	for _, attempt := range []struct {
		instance, account, session string
		release                    bool
	}{
		{i.id, "bot", "s", false}, {i.id, "bot", "s", false},
		{i.id, "bot2", "s", false}, {"another", "bot", "s", true}, {"another", "bot", "s", true},
		{i.id, "bot", "history-only", true}, {i.id, "bot", "history-only", true},
	} {
		got, err := service.DeleteChannelSession(ctx, attempt.instance, attempt.account, attempt.session)
		if err != nil || got != attempt.release {
			t.Fatal(attempt, got, err)
		}
		var exists bool
		if err := m.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM harness_sessions WHERE id=?)`, attempt.session).Scan(&exists); err != nil || exists == attempt.release {
			t.Fatal("provider", exists, attempt, err)
		}
		page, err := m.SessionMessages(ctx, attempt.instance, attempt.account, attempt.session, 0)
		if err != nil || len(page.Items) != 0 {
			t.Fatal(page, err)
		}
	}
	if err := m.accept(ctx, i, i.auth, i.cfg, channelproto.Batch{Messages: []channelproto.Message{message("msg", "alice")}}); err != nil {
		t.Fatal(err)
	}
	var status, body, reply, token string
	if err := m.db.QueryRow(`SELECT status,text,reply,context FROM harness_channel_messages WHERE instance='test' AND account='bot' AND id='msg'`).Scan(&status, &body, &reply, &token); err != nil || status != "sent" || body+reply+token != "" {
		t.Fatal("replayed or exposed deleted message", status, err)
	}
	items, err := m.Sessions(ctx, i.id)
	if err != nil || len(items) != 0 {
		t.Fatal(items, err)
	}
}

func TestDeleteChannelSessionRefusalsAndScheduledOwner(t *testing.T) {
	ctx := t.Context()
	m, i := fixture(t, nil)
	store, err := hr.NewStore(ctx, m.db)
	if err != nil {
		t.Fatal(err)
	}
	s := hr.NewService(store, nil, "model")
	if _, err = m.db.Exec(`INSERT INTO harness_sessions(id,cwd,title,mode,model,created_at,updated_at) VALUES('s','workspace','title','default','fixture','2026-01-01','2026-01-01');
INSERT INTO harness_channel_messages(instance,account,id,conversation,sender,context,text,status,session_id,client_id,workspace,created_ms) VALUES('test','bot','msg','alice','alice','token','prompt','waiting_task','s','key','workspace',1)`); err != nil {
		t.Fatal(err)
	}
	if _, err = s.DeleteChannelSession(ctx, "elsewhere", "bot", "s"); !errors.Is(err, harness.ErrNotFound) {
		t.Fatal(err)
	}
	if _, err = s.DeleteChannelSession(ctx, i.id, "bot", ""); !errors.Is(err, harness.ErrInvalidInput) {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		state string
		want  error
	}{{"waiting_task", harness.ErrBusy}, {"sending", harness.ErrBusy}, {"unknown", harness.ErrReceiptConflict}} {
		if _, err = m.db.Exec(`UPDATE harness_channel_messages SET status=?`, tc.state); err != nil {
			t.Fatal(err)
		}
		if _, err = s.DeleteChannelSession(ctx, i.id, "bot", "s"); !errors.Is(err, tc.want) {
			t.Fatal(tc.state, err)
		}
	}
	if _, err = m.db.Exec(`UPDATE harness_channel_messages SET status='sent';
CREATE TRIGGER refuse_delete BEFORE DELETE ON harness_sessions BEGIN SELECT RAISE(ABORT,'cannot delete'); END;`); err != nil {
		t.Fatal(err)
	}
	if _, err = s.DeleteChannelSession(ctx, i.id, "bot", "s"); err == nil {
		t.Fatal("purge must fail")
	}
	page, err := m.SessionMessages(ctx, i.id, "bot", "s", 0)
	if err != nil || len(page.Items) != 1 || page.Items[0].Preview != "prompt" {
		t.Fatal("lost history on failed deletion", page, err)
	}
	if _, err = m.db.Exec(`DROP TRIGGER refuse_delete; CREATE TABLE harness_schedule_occurrences(session_id TEXT); INSERT INTO harness_schedule_occurrences VALUES('s')`); err != nil {
		t.Fatal(err)
	}
	if released, err := s.DeleteChannelSession(ctx, i.id, "bot", "s"); err != nil || released {
		t.Fatal("deleted scheduled run", released, err)
	}
}

func TestDeleteChannelSessionProtectsUnmarkedHomeReferences(t *testing.T) {
	ctx := t.Context()
	m, i := fixture(t, nil)
	store, err := hr.NewStore(ctx, m.db)
	if err != nil {
		t.Fatal(err)
	}
	s := hr.NewService(store, nil, "model")
	for _, tc := range []struct{ id, home string }{
		{"current", `{"revision":1,"main_session_id":"current","main_origin":"bot"}`},
		{"past", `{"revision":2,"past_sessions":[{"session_id":"past"}]}`},
		{"unknown", `{"revision":`},
	} {
		t.Run(tc.id, func(t *testing.T) {
			if _, err := m.db.Exec(`INSERT OR REPLACE INTO harness_node_meta(key,value) VALUES('personal.home.v1',?)`, tc.home); err != nil {
				t.Fatal(err)
			}
			if _, err := m.db.Exec(`INSERT INTO harness_sessions(id,cwd,title,mode,model,created_at,updated_at) VALUES(?,'workspace','title','default','fixture','','')`, tc.id); err != nil {
				t.Fatal(err)
			}
			if _, err := m.db.Exec(`INSERT INTO harness_channel_messages(instance,account,id,conversation,sender,context,text,status,session_id,client_id,workspace,created_ms)
VALUES(?,'bot',?,'chat','alice','token','prompt','sent',?,'key','workspace',1)`, i.id, tc.id, tc.id); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if released, err := s.DeleteChannelSession(ctx, i.id, "bot", tc.id); err != nil || released {
					t.Fatal("released unmarked topic", released, err)
				}
			}
			var home string
			if err := m.db.QueryRow(`SELECT value FROM harness_node_meta WHERE key='personal.home.v1'`).Scan(&home); err != nil || home != tc.home {
				t.Fatal("changed home", home, err)
			}
			var cleared bool
			if err := m.db.QueryRow(`SELECT history_deleted=1 AND text='' FROM harness_channel_messages m JOIN harness_sessions s ON s.id=m.session_id WHERE s.id=?`, tc.id).Scan(&cleared); err != nil || !cleared {
				t.Fatal("expected only channel history to be cleared", cleared, err)
			}
		})
	}
}

func TestDeleteChannelSessionProtectsEvictedBotTopic(t *testing.T) {
	ctx := t.Context()
	m, i := fixture(t, nil)
	store, err := hr.NewStore(ctx, m.db)
	if err != nil {
		t.Fatal(err)
	}
	s := hr.NewService(store, nil, "model")
	ws := t.TempDir()
	h, err := s.NewPersonalTopic(ctx, ws, harness.ApprovalAsk, 0)
	if err != nil {
		t.Fatal(err)
	}
	id := h.MainSessionID
	// The last channel to be cleared has no marker. The previous channel's
	// tombstone must protect the topic even after the home forgets it.
	if _, err := m.db.Exec(`INSERT INTO harness_channel_messages(instance,account,id,conversation,sender,context,text,status,session_id,client_id,workspace,created_ms,bot_bridged)
VALUES(?,'bot','a','chat','alice','','prompt','sent',?,'key','workspace',1,1),
('second','bot','b','chat','alice','','prompt','sent',?,'key','workspace',1,0)`, i.id, id, id); err != nil {
		t.Fatal(err)
	}
	for range 51 {
		h, err = s.NewPersonalTopic(ctx, ws, harness.ApprovalAsk, h.Revision)
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(h.PastSessions) != 50 {
		t.Fatalf("history length = %d", len(h.PastSessions))
	}
	var raw string
	if err := m.db.QueryRow(`SELECT value FROM harness_node_meta WHERE key='personal.home.v1'`).Scan(&raw); err != nil || strings.Contains(raw, id) {
		t.Fatal("expected topic to have left the stored history", err)
	}
	for _, instance := range []string{i.id, "second", "second", i.id} {
		if released, err := s.DeleteChannelSession(ctx, instance, "bot", id); err != nil || released {
			t.Fatal("lost evicted topic", instance, released, err)
		}
	}
	if _, err := store.Session(ctx, id); err != nil {
		t.Fatal("lost original session", err)
	}
}

func TestChannelSessionStatusUsesLatestRunAndCheckpoint(t *testing.T) {
	ctx := context.Background()
	m, i := fixture(t, nil)
	if _, err := hr.NewStore(ctx, m.db); err != nil {
		t.Fatal(err)
	}
	_, err := m.db.Exec(`INSERT INTO harness_sessions(id,cwd,title,mode,model,created_at,updated_at) VALUES('s','workspace','任务','default','fixture','2026-01-01','2026-01-01');
INSERT INTO harness_channel_messages(instance,account,id,conversation,sender,context,text,status,session_id,client_id,workspace,created_ms) VALUES('test','bot','in','chat','alice','','prompt','sent','s','final','workspace',1);
INSERT INTO harness_runs(id,session_id,input_id,status,created_at,updated_at) VALUES('old','s','old-in','completed','2026-01-01','2026-01-01'),('r','s','in','waiting_input','2026-01-02','2026-01-02');
INSERT INTO harness_inputs(id,run_id,content) VALUES('in','r','[]');
INSERT INTO harness_executions(run_id,session_id,input_id,status,version,attempt_id,attempt,root_budget_id,config,input_digest,manifest,created_at,updated_at) VALUES('r','s','in','waiting_input',1,'attempt',1,'r','{}','','{"CheckpointSHA":"current","TaskWaits":[{}]}','2026-01-02','2026-01-02');
INSERT INTO harness_execution_wakeups VALUES('r','older-checkpoint',3,0)`)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ sql, want string }{
		{"", "waiting_tasks"},
		{`UPDATE harness_execution_wakeups SET checkpoint_sha='current'`, "blocked"},
		{`UPDATE harness_executions SET manifest='{"CheckpointSHA":"next","Interrupts":[{}],"TaskWaits":[{}]}'`, "waiting_approval"},
		{`UPDATE harness_executions SET status='completed'`, "completed"},
	} {
		if tc.sql != "" {
			if _, err := m.db.Exec(tc.sql); err != nil {
				t.Fatal(err)
			}
		}
		items, err := m.Sessions(ctx, i.id)
		if err != nil || len(items) != 1 || items[0].Status != tc.want {
			t.Fatal(items, tc.want, err)
		}
	}
	page, err := m.SessionMessages(ctx, i.id, "bot", "s", 0)
	if err != nil || len(page.Items) != 1 || page.Items[0].Status != "sent" {
		t.Fatal("lost delivery status", page, err)
	}
}

func TestSessionHistoryGroupsBeforeLimitAndKeepsMessageScope(t *testing.T) {
	ctx := context.Background()
	m, i := fixture(t, nil)
	if _, err := hr.NewStore(ctx, m.db); err != nil {
		t.Fatal(err)
	}
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	insert := func(account, id, session, text, status string, ms int) {
		t.Helper()
		_, err := tx.Exec(`INSERT INTO harness_channel_messages(instance,account,id,conversation,sender,context,text,status,session_id,client_id,workspace,created_ms) VALUES(?,?,?,'chat','alice','',?,?,?,?,?,?)`, i.id, account, id, text, status, session, id, i.cfg.Workspace, ms)
		if err != nil {
			t.Fatal(err)
		}
	}
	for n := range 101 {
		insert("bot", fmt.Sprint(n), fmt.Sprintf("older-%03d", n), "older prompt", "sent", n)
	}
	insert("bot", "start", "busy", "/new", "sent", 200)
	insert("bot", "approval", "busy", "/approve\tPRIVATE", "sent", 201)
	insert("bot", "first", "busy", "https://example.org/?q=private  播客概要", "sent", 202)
	for n := range 120 {
		insert("bot", fmt.Sprintf("q%d", n), "busy", "消息", "sent", 203+n)
	}
	insert("second", "same", "busy", "/help", "unknown", 400)
	insert("bot", "same", "", "", "unknown", 500)
	if _, err = tx.Exec(`UPDATE harness_channel_messages SET status='send_rejected' WHERE session_id='older-100'`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(`INSERT INTO harness_sessions(id,cwd,title,mode,model,created_at,updated_at) VALUES('older-100',?,'已保存的标题','default','model','2020-01-01','2020-01-01')`, i.cfg.Workspace); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	items, err := m.Sessions(ctx, i.id)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 101 || items[0].Account != "second" || items[0].Title != "渠道会话 busy" || items[1].Title != "播客概要" || items[1].Messages != 123 || items[2].Title != "已保存的标题" || items[99].SessionID != "older-003" || items[100].SessionID != "" {
		t.Fatalf("wrong session groups: %+v", items)
	}
	if items[0].DeliveryStatus != "unknown" || items[1].DeliveryStatus != "" || items[2].DeliveryStatus != "send_rejected" || items[100].DeliveryStatus != "unknown" {
		t.Fatal("delivery diagnostics crossed session or account boundaries")
	}
	if items[0].ReviewMessageID != "" || items[100].ReviewPreview != "" {
		t.Fatal("non-Feishu sessions exposed a review action")
	}
	var before int64
	seen := map[string]bool{}
	for _, want := range []int{50, 50, 23} {
		page, err := m.SessionMessages(ctx, i.id, "bot", "busy", before)
		if err != nil || len(page.Items) != want {
			t.Fatal(page, err)
		}
		for _, msg := range page.Items {
			if seen[msg.ID] || msg.ID == "same" || msg.Status != "sent" || msg.ID == "approval" && msg.Preview != "/approve" {
				t.Fatalf("wrong message: %+v", msg)
			}
			seen[msg.ID] = true
		}
		before = page.NextBefore
	}
	if before != 0 || len(seen) != 123 {
		t.Fatal("last page", before, len(seen))
	}
	if err = m.ReviewMessage(ctx, i.id, "second", "same"); err != nil {
		t.Fatal(err)
	}
	p, err := m.SessionMessages(ctx, i.id, "bot", "", 0)
	if err != nil || len(p.Items) != 1 || p.Items[0].Status != "unknown" {
		t.Fatal("unbound delivery lost or wrong account reviewed", p, err)
	}
}

func TestFeishuSessionReviewAdvancesWithoutReplay(t *testing.T) {
	ctx := t.Context()
	m, i := feishuFixture(t)
	if _, err := hr.NewStore(ctx, m.db); err != nil {
		t.Fatal(err)
	}
	longPrompt := strings.Repeat("消", 100)
	for _, record := range []struct{ account, session, id, prompt, status string }{
		{"bot", "s", "one", "/approve PRIVATE", "unknown"},
		{"bot", "s", "two", longPrompt, "unknown"},
		{"bot", "s", "final", "reply", "send_rejected"},
		{"another", "s", "one", "https://example.org/?q=secret", "unknown"},
		{"bot", "", "unlinked", "", "unknown"},
	} {
		_, err := m.db.ExecContext(ctx, `INSERT INTO harness_channel_messages(instance,account,session_id,id,conversation,sender,context,text,status,client_id,workspace,created_ms) VALUES(?,?,?,?,'chat','alice','',?,?,'key',?,1)`, i.id, record.account, record.session, record.id, record.prompt, record.status, i.cfg.Workspace)
		if err != nil {
			t.Fatal(err)
		}
	}
	check := func(id, preview string) {
		t.Helper()
		rows, err := m.Sessions(ctx, i.id)
		if err != nil || len(rows) != 3 {
			t.Fatalf("review lookup: %d %v", len(rows), err)
		}
		for _, s := range rows {
			switch {
			case s.Account == "another":
				if s.ReviewMessageID != "one" || s.ReviewPreview != "example.org" {
					t.Fatal("foreign account review changed or leaked the URL", s)
				}
			case s.SessionID == "":
				if s.ReviewMessageID != "unlinked" || s.ReviewPreview != "无文本预览" {
					t.Fatal("sessionless review mixed with linked messages", s)
				}
			default:
				if s.ReviewMessageID != id || s.ReviewPreview != preview || s.DeliveryStatus != "send_rejected" {
					t.Fatal("wrong pending review", s)
				}
			}
		}
	}
	check("one", "/approve")
	if err := m.ReviewMessage(ctx, i.id, "bot", "one"); err != nil {
		t.Fatal(err)
	}
	if err := m.ReviewMessage(ctx, i.id, "bot", "one"); err == nil {
		t.Fatal("used review was accepted twice")
	}
	check("two", strings.Repeat("消", 64)+"…")
	if err := m.ReviewMessage(ctx, i.id, "bot", "two"); err != nil {
		t.Fatal(err)
	}
	check("", "")
	var reviewed, queued int
	if err := m.db.QueryRowContext(ctx, `SELECT count(CASE WHEN status='reviewed' THEN 1 END),count(CASE WHEN status IN ('queued','ready','running','sending') THEN 1 END) FROM harness_channel_messages`).Scan(&reviewed, &queued); err != nil || reviewed != 2 || queued != 0 {
		t.Fatal("review replayed delivery", reviewed, queued, err)
	}
}
