package channels

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/channelproto"
	"github.com/omengye/deerflow-acp/go-harness/internal/automation"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
)

func enqueuePull(t *testing.T, m *Manager, instance, workspace, occurrence string) {
	t.Helper()
	ctx := context.Background()
	source := automation.Source{Kind: "buzz", Account: "bot", Sender: "alice", Workspace: workspace}
	spec := automation.Spec{Name: "pulled", Workspace: workspace, Source: &source, Notify: &automation.NotificationTarget{Channel: instance, Account: "bot", Conversation: "room", Sender: "alice", ReplyTo: "message-1"}}
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err = EnqueuePullNotificationTx(ctx, tx, spec, automation.Occurrence{ID: occurrence, ScheduleID: "task-" + occurrence, Outcome: automation.Outcome{Status: "completed", Text: "done"}}); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func outboxState(t *testing.T, m *Manager, occurrence string) string {
	t.Helper()
	states, err := m.ScheduleDeliveryStates(context.Background(), []string{occurrence})
	if err != nil {
		t.Fatal(err)
	}
	return states[occurrence]
}

func TestPullOutboxLifecycleSharesStatusMachine(t *testing.T) {
	m, i := fixture(t, nil)
	ctx := context.Background()
	workspace := i.cfg.Workspace
	// The instance deliberately collides with a plugin channel name: the
	// worker must still never push a pull row.
	enqueuePull(t, m, i.id, workspace, "one")
	never := &fakeTransport{call: func(context.Context, string, any, any) error {
		t.Fatal("worker sent a pull notification")
		return nil
	}}
	if handled, err := m.process(ctx, i, never, i.auth, i.cfg); err != nil || handled {
		t.Fatal(handled, err)
	}
	if other, err := m.PullPending(ctx, i.id, "other-account", workspace, 20); err != nil || len(other) != 0 {
		t.Fatal("pull rows leaked across accounts", other, err)
	}
	pending, err := m.PullPending(ctx, i.id, "bot", workspace, 20)
	if err != nil || len(pending) != 1 {
		t.Fatal(pending, err)
	}
	v := pending[0]
	if v.ID != "one" || v.Text != "定时任务「pulled」已完成\n\ndone" || v.Target.ReplyTo != "message-1" || v.Target.Conversation != "room" || v.Source.Sender != "alice" || v.Status != "ready" {
		t.Fatal(v)
	}
	if err = m.PullAck(ctx, i.id, "bot", "one", "delivered"); !errors.Is(err, automation.ErrConflict) {
		t.Fatal("ack before claim accepted", err)
	}
	if err = m.PullClaim(ctx, i.id, "bot", "one"); err != nil {
		t.Fatal(err)
	}
	if err = m.PullClaim(ctx, i.id, "bot", "one"); !errors.Is(err, automation.ErrConflict) {
		t.Fatal("double claim accepted", err)
	}
	if err = m.PullAck(ctx, i.id, "bot", "one", "bogus"); !errors.Is(err, automation.ErrInvalid) {
		t.Fatal(err)
	}
	for range 2 { // repeating the recorded outcome is idempotent
		if err = m.PullAck(ctx, i.id, "bot", "one", "delivered"); err != nil {
			t.Fatal(err)
		}
	}
	if state := outboxState(t, m, "one"); state != "sent" {
		t.Fatal(state)
	}

	// A known non-delivery is retried with backoff, then becomes terminal.
	enqueuePull(t, m, i.id, workspace, "two")
	for attempt := 1; attempt <= maxScheduledDeliveryRetries+1; attempt++ {
		if _, err = m.db.Exec(`UPDATE harness_channel_messages SET retry_at_ms=0 WHERE id='schedule-two'`); err != nil {
			t.Fatal(err)
		}
		if err = m.PullClaim(ctx, i.id, "bot", "two"); err != nil {
			t.Fatal(attempt, err)
		}
		if err = m.PullAck(ctx, i.id, "bot", "two", "ready"); err != nil {
			t.Fatal(attempt, err)
		}
		if attempt == 1 {
			var retryAt int64
			if err = m.db.QueryRow(`SELECT retry_at_ms FROM harness_channel_messages WHERE id='schedule-two'`).Scan(&retryAt); err != nil || retryAt < time.Now().Add(25*time.Second).UnixMilli() {
				t.Fatal("no backoff", retryAt, err)
			}
			if again, err := m.PullPending(ctx, i.id, "bot", workspace, 20); err != nil || len(again) != 0 {
				t.Fatal("retried before backoff", again, err)
			}
		}
	}
	if state := outboxState(t, m, "two"); state != "send_failed" {
		t.Fatal(state)
	}

	// A claimed send whose acknowledgement was lost is quarantined, not replayed.
	enqueuePull(t, m, i.id, workspace, "three")
	if err = m.PullClaim(ctx, i.id, "bot", "three"); err != nil {
		t.Fatal(err)
	}
	if _, err = m.db.Exec(`UPDATE harness_channel_messages SET delivery_updated_ms=1 WHERE id='schedule-three'`); err != nil {
		t.Fatal(err)
	}
	if _, err = m.PullPending(ctx, i.id, "bot", workspace, 20); err != nil {
		t.Fatal(err)
	}
	if state := outboxState(t, m, "three"); state != "unknown" {
		t.Fatal(state)
	}
	if _, err = m.PullGet(ctx, i.id, "bot", workspace, "missing"); !errors.Is(err, automation.ErrNotFound) {
		t.Fatal(err)
	}
}

func TestPullSendSurvivesRestartButWorkerSendDoesNot(t *testing.T) {
	m, i := fixture(t, nil)
	ctx := context.Background()
	enqueuePull(t, m, "buzz", i.cfg.Workspace, "pulled")
	enqueueScheduleNotification(t, m, i, "pushed")
	if err := m.PullClaim(ctx, "buzz", "bot", "pulled"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.db.Exec(`UPDATE harness_channel_messages SET status='sending' WHERE id='schedule-pushed'`); err != nil {
		t.Fatal(err)
	}
	restarted, err := New(ctx, m.db, nil)
	if err != nil {
		t.Fatal(err)
	}
	if state := outboxState(t, restarted, "pushed"); state != "unknown" {
		t.Fatal("interrupted worker send not quarantined", state)
	}
	if state := outboxState(t, restarted, "pulled"); state != "sending" {
		t.Fatal("adapter-owned send was quarantined by a daemon restart", state)
	}
	if err = restarted.PullAck(ctx, "buzz", "bot", "pulled", "delivered"); err != nil {
		t.Fatal(err)
	}
}

func TestLegacyScheduleDeliveriesMigrateIntoSharedOutbox(t *testing.T) {
	ctx := context.Background()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err = db.DB().Exec(`CREATE TABLE harness_schedule_deliveries(id TEXT PRIMARY KEY,schedule_id TEXT NOT NULL,target BLOB NOT NULL,source BLOB NOT NULL,account TEXT NOT NULL,workspace TEXT NOT NULL,text TEXT NOT NULL,status TEXT NOT NULL,updated_ms INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	target := []byte(`{"channel":"buzz","account":"bot","conversation":"room","sender":"alice","reply_to":"m1"}`)
	source := []byte(`{"kind":"buzz","account":"bot","sender":"alice","workspace":"/w","session_id":"s1"}`)
	for _, row := range [][2]string{{"ready-one", "ready"}, {"sent-one", "delivered"}, {"inflight", "sending"}} {
		if _, err = db.DB().Exec(`INSERT INTO harness_schedule_deliveries VALUES(?,?,?,?,'bot','/w','Scheduled task: x',?,?)`, row[0], "schedule", target, source, row[1], time.Now().UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	m, err := New(ctx, db.DB(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var legacy bool
	if err = db.DB().QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE name='harness_schedule_deliveries')`).Scan(&legacy); err != nil || legacy {
		t.Fatal("legacy outbox kept", legacy, err)
	}
	states, err := m.ScheduleDeliveryStates(ctx, []string{"ready-one", "sent-one", "inflight"})
	if err != nil || states["ready-one"] != "ready" || states["sent-one"] != "sent" || states["inflight"] != "sending" {
		t.Fatal(states, err)
	}
	pending, err := m.PullPending(ctx, "buzz", "bot", "/w", 20)
	if err != nil || len(pending) != 1 || pending[0].ID != "ready-one" || pending[0].ScheduleID != "schedule" || pending[0].Target.ReplyTo != "m1" || pending[0].Source.SessionID != "s1" || pending[0].Text != "Scheduled task: x" {
		t.Fatal(pending, err)
	}
	if err = m.PullAck(ctx, "buzz", "bot", "inflight", "delivered"); err != nil {
		t.Fatal("migrated in-flight send cannot be acknowledged", err)
	}
	if _, err = New(ctx, db.DB(), nil); err != nil {
		t.Fatal("migration is not idempotent", err)
	}
}

func TestPruneScheduleDeliveriesFollowsOccurrenceHistory(t *testing.T) {
	m, i := fixture(t, nil)
	ctx := context.Background()
	if err := m.PruneScheduleDeliveries(ctx); err != nil {
		t.Fatal("prune without scheduler tables", err)
	}
	if _, err := m.db.Exec(`CREATE TABLE harness_schedule_occurrences(id TEXT PRIMARY KEY);INSERT INTO harness_schedule_occurrences VALUES('kept')`); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"kept", "gone", "gone-ready"} {
		enqueuePull(t, m, "buzz", i.cfg.Workspace, id)
	}
	if _, err := m.db.Exec(`UPDATE harness_channel_messages SET status='sent' WHERE id IN ('schedule-kept','schedule-gone')`); err != nil {
		t.Fatal(err)
	}
	if err := m.PruneScheduleDeliveries(ctx); err != nil {
		t.Fatal(err)
	}
	states, err := m.ScheduleDeliveryStates(ctx, []string{"kept", "gone", "gone-ready"})
	if err != nil || len(states) != 2 || states["kept"] != "sent" || states["gone-ready"] != "ready" {
		t.Fatal(states, err)
	}
}

// A legacy row that cannot be copied (here its id is already taken by an
// unrelated message) keeps the legacy table instead of being dropped.
func TestLegacyScheduleDeliveriesKeptWhenMigrationIsIncomplete(t *testing.T) {
	ctx := context.Background()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err = New(ctx, db.DB(), nil); err != nil {
		t.Fatal(err)
	}
	if _, err = db.DB().Exec(`CREATE TABLE harness_schedule_deliveries(id TEXT PRIMARY KEY,schedule_id TEXT NOT NULL,target BLOB NOT NULL,source BLOB NOT NULL,account TEXT NOT NULL,workspace TEXT NOT NULL,text TEXT NOT NULL,status TEXT NOT NULL,updated_ms INTEGER NOT NULL);
INSERT INTO harness_schedule_deliveries VALUES('taken','task','{"channel":"buzz"}','{}','bot','/w','x','ready',1);
INSERT INTO harness_channel_messages(instance,account,id,conversation,sender,context,text,status,client_id,workspace,created_ms) VALUES('buzz','bot','schedule-taken','c','s','','hi','sent','df-X','/w',1)`); err != nil {
		t.Fatal(err)
	}
	if _, err = New(ctx, db.DB(), nil); err == nil {
		t.Fatal("incomplete migration accepted")
	}
	var legacy int
	if err = db.DB().QueryRow(`SELECT count(*) FROM harness_schedule_deliveries`).Scan(&legacy); err != nil || legacy != 1 {
		t.Fatal("legacy outbox dropped after an incomplete migration", legacy, err)
	}
}

// Retention removes only proven notifications: an inbound message whose id
// looks like one keeps its deduplication record and is never run twice.
func TestPruneKeepsInboundDeduplicationRecords(t *testing.T) {
	runs := 0
	m, i := fixture(t, func(_ context.Context, _, _, _, _ string, bind func(string) error) (automation.Outcome, error) {
		runs++
		if err := bind("session"); err != nil {
			return automation.Outcome{}, err
		}
		return automation.Outcome{Status: "completed", Text: "reply"}, nil
	})
	ctx := context.Background()
	if _, err := m.db.Exec(`CREATE TABLE harness_schedule_occurrences(id TEXT PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	ok := &fakeTransport{call: func(_ context.Context, _ string, _, out any) error { return assign(out, map[string]bool{"sent": true}) }}
	deliver := func() {
		t.Helper()
		if err := m.accept(ctx, i, i.auth, i.cfg, channelproto.Batch{Messages: []channelproto.Message{message("schedule-chat-42", "alice")}}); err != nil {
			t.Fatal(err)
		}
		for {
			handled, err := m.process(ctx, i, ok, i.auth, i.cfg)
			if err != nil {
				t.Fatal(err)
			}
			if !handled {
				return
			}
		}
	}
	deliver()
	waitMessageState(t, m, "schedule-chat-42", "sent")
	if err := m.PruneScheduleDeliveries(ctx); err != nil {
		t.Fatal(err)
	}
	deliver()
	if runs != 1 {
		t.Fatal("pruned deduplication record let a provider redelivery run again", runs)
	}
}

// Pull notifications carry their own schedule identity: it survives
// schedule history retention and a daemon restart.
func TestPullKeepsScheduleIDAfterHistoryPruneAndRestart(t *testing.T) {
	m, i := fixture(t, nil)
	ctx := context.Background()
	// The occurrence is already gone from history, as after retention.
	if _, err := m.db.Exec(`CREATE TABLE harness_schedule_occurrences(id TEXT PRIMARY KEY,schedule_id TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	enqueuePull(t, m, "buzz", i.cfg.Workspace, "oldest")
	enqueuePull(t, m, "buzz", i.cfg.Workspace, "claimed")
	if err := m.PullClaim(ctx, "buzz", "bot", "claimed"); err != nil {
		t.Fatal(err)
	}
	if err := m.PruneScheduleDeliveries(ctx); err != nil {
		t.Fatal(err)
	}
	for _, manager := range []*Manager{m, nil} {
		if manager == nil {
			restarted, err := New(ctx, m.db, nil)
			if err != nil {
				t.Fatal(err)
			}
			manager = restarted
		}
		pending, err := manager.PullPending(ctx, "buzz", "bot", i.cfg.Workspace, 20)
		if err != nil || len(pending) != 1 || pending[0].ID != "oldest" || pending[0].ScheduleID != "task-oldest" {
			t.Fatal("poll lost the schedule id", pending, err)
		}
		claimed, err := manager.PullGet(ctx, "buzz", "bot", i.cfg.Workspace, "claimed")
		if err != nil || claimed.Status != "sending" || claimed.ScheduleID != "task-claimed" {
			t.Fatal("claim lost the schedule id", claimed, err)
		}
	}
}

// Lifecycle changes of a plugin channel never rewrite an independent
// adapter's pull rows, even when the plugin instance has the same name.
func TestPluginLifecycleLeavesSameNamePullRowsAlone(t *testing.T) {
	for _, change := range []string{"logout", "disable", "workspace", "login.start"} {
		t.Run(change, func(t *testing.T) {
			m, i := fixture(t, nil)
			ctx := context.Background()
			workspace := i.cfg.Workspace // the adapter's workspace; Configure edits i.cfg
			enqueuePull(t, m, i.id, workspace, "ready")
			enqueuePull(t, m, i.id, workspace, "sending")
			enqueueScheduleNotification(t, m, i, "pushed")
			if err := m.PullClaim(ctx, i.id, "bot", "sending"); err != nil {
				t.Fatal(err)
			}
			var err error
			switch change {
			case "logout", "login.start":
				_, err = m.Login(ctx, i.id, change, "", "")
			case "disable":
				_, err = m.Configure(ctx, i.id, i.revision, "", nil, false)
			case "workspace":
				_, err = m.Configure(ctx, i.id, i.revision, t.TempDir(), nil, true)
			}
			if err != nil && change != "login.start" {
				t.Fatal(err)
			}
			if state := outboxState(t, m, "pushed"); state != "unknown" {
				t.Fatal("plugin row not quarantined by its own lifecycle change", state)
			}
			pending, err := m.PullPending(ctx, i.id, "bot", workspace, 20)
			if err != nil || len(pending) != 1 || pending[0].ID != "ready" {
				t.Fatal("ready pull row no longer pollable", pending, err)
			}
			if err = m.PullAck(ctx, i.id, "bot", "sending", "delivered"); err != nil {
				t.Fatal("claimed pull row can no longer be acknowledged", err)
			}
		})
	}
}

func TestDesktopOutboxEnqueuePollAckAndPrune(t *testing.T) {
	m, i := fixture(t, nil)
	ctx := context.Background()
	workspace := i.cfg.Workspace
	due := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)

	enqueueDesktop := func(occID, conversation, name, status, trigger, text string) {
		t.Helper()
		tx, err := m.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		spec := automation.Spec{
			Name:      name,
			Workspace: workspace,
			Source:    &automation.Source{Kind: "desktop", Workspace: workspace, SessionID: conversation},
			Notify:    &automation.NotificationTarget{Channel: "desktop", Account: "local", Conversation: conversation, Sender: "desktop"},
		}
		occ := automation.Occurrence{
			ID:         occID,
			ScheduleID: "sched-" + occID,
			Due:        due,
			Trigger:    trigger,
			Outcome:    automation.Outcome{Status: status, SessionID: "run-" + occID, Text: text},
		}
		if err = EnqueueDesktopNotificationTx(ctx, tx, spec, occ); err != nil {
			t.Fatal(err)
		}
		if err = tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}

	enqueueDesktop("occ-1", "origin-session-1", "日报", "completed", "", "一切正常")
	enqueueDesktop("occ-2", "desktop", "系统巡检", "needs_attention", "manual", "需要检查权限")

	// Plugin worker and Buzz pull must never see desktop rows.
	never := &fakeTransport{call: func(context.Context, string, any, any) error {
		t.Fatal("worker sent a desktop notification")
		return nil
	}}
	if handled, err := m.process(ctx, i, never, i.auth, i.cfg); err != nil || handled {
		t.Fatal(handled, err)
	}
	if buzz, err := m.PullPending(ctx, "buzz", "bot", workspace, 20); err != nil || len(buzz) != 0 {
		t.Fatal("desktop rows leaked to buzz", buzz, err)
	}

	items, err := m.DesktopPending(ctx, 50)
	if err != nil || len(items) != 2 {
		t.Fatal(items, err)
	}
	if items[0].ID != "occ-1" || items[0].ScheduleID != "sched-occ-1" || items[0].ScheduleName != "日报" ||
		items[0].SourceSessionID != "origin-session-1" || items[0].RunSessionID != "run-occ-1" ||
		items[0].Status != "completed" || items[0].Trigger != "" || items[0].Due != due.Format(time.RFC3339) ||
		items[0].Text != "定时任务「日报」已完成\n\n一切正常" || items[0].DeliveryStatus != "ready" {
		t.Fatalf("unexpected first desktop delivery: %+v", items[0])
	}
	if items[1].ID != "occ-2" || items[1].SourceSessionID != "" || items[1].Trigger != "manual" || items[1].Status != "needs_attention" {
		t.Fatalf("unexpected second desktop delivery: %+v", items[1])
	}

	// Ack occ-1 twice to confirm idempotency.
	for range 2 {
		if err = m.DesktopAck(ctx, []string{"occ-1"}); err != nil {
			t.Fatal(err)
		}
	}
	if state := outboxState(t, m, "occ-1"); state != "sent" {
		t.Fatal("expected sent state, got", state)
	}
	remaining, err := m.DesktopPending(ctx, 50)
	if err != nil || len(remaining) != 1 || remaining[0].ID != "occ-2" {
		t.Fatal(remaining, err)
	}

	// PruneScheduleDeliveries keeps ready desktop rows and prunes aged-out sent rows.
	if _, err = m.db.Exec(`CREATE TABLE harness_schedule_occurrences(id TEXT PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	if err = m.PruneScheduleDeliveries(ctx); err != nil {
		t.Fatal(err)
	}
	states, err := m.ScheduleDeliveryStates(ctx, []string{"occ-1", "occ-2"})
	if err != nil || len(states) != 1 || states["occ-2"] != "ready" {
		t.Fatal("unexpected states after prune", states, err)
	}
}
