package channels

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/channelproto"
	"github.com/omengye/deerflow-acp/go-harness/internal/automation"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
)

func messageKind(t *testing.T, m *Manager, id string) (kind, occurrence, schedule string) {
	t.Helper()
	if err := m.db.QueryRow(`SELECT kind,occurrence_id,schedule_id FROM harness_channel_messages WHERE id=?`, id).Scan(&kind, &occurrence, &schedule); err != nil {
		t.Fatal(err)
	}
	return
}

// A provider message id that merely looks like a scheduled notification is
// ordinary user input: it keeps its kind, and an ambiguous reply to it still
// fences the conversation.
func TestInboundScheduleLikeIDIsAnOrdinaryMessage(t *testing.T) {
	runs := 0
	m, i := fixture(t, func(_ context.Context, _, _, _, _ string, bind func(string) error) (automation.Outcome, error) {
		runs++
		if err := bind("session"); err != nil {
			return automation.Outcome{}, err
		}
		return automation.Outcome{Status: "completed", Text: "reply"}, nil
	})
	ctx := context.Background()
	if err := m.accept(ctx, i, i.auth, i.cfg, channelproto.Batch{Messages: []channelproto.Message{message("schedule-chat-42", "alice")}}); err != nil {
		t.Fatal(err)
	}
	if kind, _, _ := messageKind(t, m, "schedule-chat-42"); kind != "" {
		t.Fatal("inbound message classified as a scheduled notification", kind)
	}
	lost := &fakeTransport{call: func(context.Context, string, any, any) error { return errors.New("connection lost") }}
	ok := &fakeTransport{call: func(_ context.Context, _ string, _, out any) error { return assign(out, map[string]bool{"sent": true}) }}
	if _, err := m.process(ctx, i, lost, i.auth, i.cfg); err == nil {
		t.Fatal("lost send not reported")
	}
	waitMessageState(t, m, "schedule-chat-42", "unknown")
	if err := m.accept(ctx, i, i.auth, i.cfg, channelproto.Batch{Messages: []channelproto.Message{message("after", "alice")}}); err != nil {
		t.Fatal(err)
	}
	if handled, err := m.process(ctx, i, ok, i.auth, i.cfg); err != nil || handled || runs != 1 {
		t.Fatal("ambiguous reply to a schedule-like id did not fence the chat", handled, err, runs)
	}

	// A real notification carries its kind and identity explicitly.
	spec := automation.Spec{Name: "日报", Workspace: i.cfg.Workspace, Notify: &automation.NotificationTarget{Channel: i.id, Account: "bot", Conversation: "alice", Sender: "alice"}}
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err = m.EnqueueNotificationTx(ctx, tx, spec, automation.Occurrence{ID: "occ", ScheduleID: "task", Outcome: automation.Outcome{Status: "completed", Text: "ok"}}); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if kind, occurrence, schedule := messageKind(t, m, "schedule-occ"); kind != MessageKindSchedule || occurrence != "occ" || schedule != "task" {
		t.Fatal("notification identity not persisted", kind, occurrence, schedule)
	}
}

// Upgrading classifies only rows whose scheduled origin is provable.
func TestMessageKindMigrationMarksOnlyProvableNotifications(t *testing.T) {
	ctx := context.Background()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err = db.DB().Exec(`CREATE TABLE harness_channel_messages(instance TEXT NOT NULL,account TEXT NOT NULL,id TEXT NOT NULL,conversation TEXT NOT NULL,sender TEXT NOT NULL,context TEXT NOT NULL,text TEXT NOT NULL,status TEXT NOT NULL,reply TEXT NOT NULL DEFAULT '',session_id TEXT NOT NULL DEFAULT '',client_id TEXT NOT NULL,workspace TEXT NOT NULL,created_ms INTEGER NOT NULL,PRIMARY KEY(instance,account,id));
CREATE TABLE harness_schedule_occurrences(id TEXT PRIMARY KEY,schedule_id TEXT NOT NULL,due_ms INTEGER NOT NULL,status TEXT NOT NULL);
INSERT INTO harness_schedule_occurrences VALUES('OCC1','S1',1,'completed'),('OCC3','S3',1,'completed'),('chat-42','S9',1,'completed');
INSERT INTO harness_channel_messages(instance,account,id,conversation,sender,context,text,status,client_id,workspace,created_ms) VALUES
('test','bot','schedule-chat-42','alice','alice','ctx','hi','sent','df-RANDOM','/w',1),
('test','bot','schedule-OCC1','alice','alice','ctx','','sent','df-schedule-OCC1','/w',1),
('wechat','bot','schedule-OCC2','alice','alice','ctx','','sent','deerflow-schedule-OCC2','/w',1),
('test','bot','schedule-OCC3','alice','alice','','','blocked','','/w',1),
('test','bot','schedule-OCC4','alice','alice','','','blocked','','/w',1)`); err != nil {
		t.Fatal(err)
	}
	m, err := New(ctx, db.DB(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	for id, want := range map[string][3]string{
		// An inbound message stays ordinary even if an occurrence shares its suffix.
		"schedule-chat-42": {"", "", ""},
		"schedule-OCC1":    {MessageKindSchedule, "OCC1", "S1"},
		// Legacy WeChat notification whose occurrence history was pruned.
		"schedule-OCC2": {MessageKindSchedule, "OCC2", ""},
		"schedule-OCC3": {MessageKindSchedule, "OCC3", "S3"},
		// A blocked row whose occurrence is gone cannot be proven: keep it.
		"schedule-OCC4": {"", "", ""},
	} {
		kind, occurrence, schedule := messageKind(t, m, id)
		if got := [3]string{kind, occurrence, schedule}; got != want {
			t.Fatal(id, got, want)
		}
	}
	// Reopening is idempotent.
	if _, err = New(ctx, db.DB(), nil); err != nil {
		t.Fatal(err)
	}
}
