package channels

import (
	"errors"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/channelproto"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	hr "github.com/omengye/deerflow-acp/go-harness/internal/runtime"
)

func TestPluginInboxCapacityExcludesPullBacklog(t *testing.T) {
	ctx := t.Context()
	m, i := fixture(t, nil)
	// The plugin has one free slot even though the adapter has 1000 pending sends.
	_, err := m.db.ExecContext(ctx, `WITH RECURSIVE seq(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM seq WHERE n<1000)
INSERT INTO harness_channel_messages(instance,account,id,conversation,sender,context,text,status,client_id,workspace,created_ms,delivery_mode,kind)
SELECT ?1,'adapter','schedule-'||n,'room','alice','','','ready','',?2,1,'pull','schedule' FROM seq
UNION ALL SELECT ?1,'bot','in-'||n,'room','alice','','hi','queued','',?2,1,'','' FROM seq WHERE n<1000`, i.id, i.cfg.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	accept := func(id string) error {
		return m.accept(ctx, i, i.auth, i.cfg, channelproto.Batch{Cursor: id, Messages: []channelproto.Message{message(id, "alice")}})
	}
	if err := accept("last"); err != nil {
		t.Fatal("pull backlog consumed plugin capacity", err)
	}
	if err := accept("overflow"); err == nil || !strings.Contains(err.Error(), "inbox is full") || i.cursor != "last" {
		t.Fatal("full plugin inbox did not preserve the cursor", i.cursor, err)
	}
}

func TestPluginPermissionsIgnoreOnlyPullSends(t *testing.T) {
	ctx := t.Context()
	m, i := fixture(t, nil)
	enqueuePull(t, m, i.id, i.cfg.Workspace, "external")
	if err := m.PullClaim(ctx, i.id, "bot", "external"); err != nil {
		t.Fatal(err)
	}
	readOnly := true
	if _, err := m.UpdatePermissions(ctx, i.id, i.revision, PermissionUpdate{Approval: harness.ApprovalAuto, ReadOnly: &readOnly}); err != nil {
		t.Fatal("adapter send blocked plugin settings", err)
	}
	if err := m.PullAck(ctx, i.id, "bot", "external", "delivered"); err != nil {
		t.Fatal(err)
	}
	enqueueScheduleNotification(t, m, i, "plugin")
	if _, err := m.db.ExecContext(ctx, `UPDATE harness_channel_messages SET status='sending' WHERE id='schedule-plugin'`); err != nil {
		t.Fatal(err)
	}
	if _, err := m.SetPermissions(ctx, i.id, i.revision, harness.ApprovalAuto); err == nil {
		t.Fatal("plugin send did not block plugin settings")
	}
}

func TestPluginHistoryKeepsSameSessionPullDeliveryIntact(t *testing.T) {
	ctx := t.Context()
	m, i := feishuFixture(t)
	store, err := hr.NewStore(ctx, m.db)
	if err != nil {
		t.Fatal(err)
	}
	service := hr.NewService(store, nil, "model")
	enqueuePull(t, m, i.id, i.cfg.Workspace, "pending")
	enqueuePull(t, m, i.id, i.cfg.Workspace, "uncertain")
	if err := m.PullClaim(ctx, i.id, "bot", "uncertain"); err != nil {
		t.Fatal(err)
	}
	if err := m.PullAck(ctx, i.id, "bot", "uncertain", "unknown"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.db.ExecContext(ctx, `UPDATE harness_channel_messages SET session_id='s' WHERE occurrence_id='uncertain'`); err != nil {
		t.Fatal(err)
	}
	if _, err := service.DeleteChannelSession(ctx, i.id, "bot", "s"); !errors.Is(err, harness.ErrNotFound) {
		t.Fatal("adapter-only session was visible to plugin deletion", err)
	}
	if _, err := m.db.ExecContext(ctx, `INSERT INTO harness_channel_messages(instance,account,id,conversation,sender,context,text,status,session_id,client_id,workspace,created_ms)
VALUES(?,'bot','in','room','alice','token','prompt','sent','s','key',?,1)`, i.id, i.cfg.Workspace); err != nil {
		t.Fatal(err)
	}
	status, err := m.Status(ctx, i.id)
	if err != nil || status.(map[string]any)["queued"] != 0 || status.(map[string]any)["unknown"] != 0 {
		t.Fatal("adapter counted in plugin status", status, err)
	}
	history, err := m.History(ctx, i.id)
	if err != nil || len(history.([]any)) != 1 {
		t.Fatal(history, err)
	}
	sessions, err := m.Sessions(ctx, i.id)
	if err != nil || len(sessions) != 1 || sessions[0].Messages != 1 || sessions[0].DeliveryStatus != "" || sessions[0].ReviewMessageID != "" {
		t.Fatal(sessions, err)
	}
	page, err := m.SessionMessages(ctx, i.id, "bot", "s", 0)
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != "in" {
		t.Fatal(page, err)
	}
	if released, err := service.DeleteChannelSession(ctx, i.id, "bot", "s"); err != nil || released {
		t.Fatal("adapter must retain its session", released, err)
	}
	pull, err := m.PullGet(ctx, i.id, "bot", i.cfg.Workspace, "uncertain")
	if err != nil || pull.Status != "unknown" || pull.Target.ReplyTo != "message-1" || pull.Text == "" {
		t.Fatal("plugin deletion changed the adapter delivery", pull, err)
	}
}

func TestPluginNotificationSkipsPullReplyContext(t *testing.T) {
	ctx := t.Context()
	m, i := fixture(t, nil)
	if err := m.accept(ctx, i, i.auth, i.cfg, channelproto.Batch{Messages: []channelproto.Message{message("in", "alice")}}); err != nil {
		t.Fatal(err)
	}
	enqueuePull(t, m, i.id, i.cfg.Workspace, "external")
	if _, err := m.db.ExecContext(ctx, `UPDATE harness_channel_messages SET conversation='alice' WHERE delivery_mode='pull'`); err != nil {
		t.Fatal(err)
	}
	enqueueScheduleNotification(t, m, i, "plugin")
	var token string
	if err := m.db.QueryRowContext(ctx, `SELECT context FROM harness_channel_messages WHERE id='schedule-plugin'`).Scan(&token); err != nil || token != "reply-token" {
		t.Fatal("wrong plugin reply context", token, err)
	}
}
