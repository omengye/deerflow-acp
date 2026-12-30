package deerflow

import (
	"context"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestDeleteChannelSessionPreservesBotTranscript(t *testing.T) {
	for _, kind := range []string{"inbound", "idle_desktop", "help_only", "alert_only", "past_unbound"} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			cfg := Config{DataDir: t.TempDir(), Engine: engineFunc(func(ctx context.Context, req harness.RunRequest, emit harness.EventHandler, _ harness.PermissionHandler) (harness.RunResult, error) {
				return harness.RunResult{StopReason: "end_turn"}, emit(ctx, harness.RunEvent{Kind: "text_delta", SessionID: req.Session.ID, RunID: req.RunID, Text: "reply"})
			})}
			c, err := Open(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if c != nil {
					c.Close()
				}
			}()
			ws := t.TempDir()
			home, err := c.service.NewPersonalTopic(ctx, ws, harness.ApprovalAuto, 0)
			if err != nil {
				t.Fatal(err)
			}
			id := home.MainSessionID
			if _, err := c.LoadSession(ctx, id, ws, false, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := c.Run(ctx, id, []harness.Content{{Type: "text", Text: "desktop before binding"}}, nil, nil); err != nil {
				t.Fatal(err)
			}
			if kind != "idle_desktop" {
				if err := c.CloseSession(ctx, id); err != nil {
					t.Fatal(err)
				}
			}
			count := func() int {
				t.Helper()
				var n int
				if err := c.store.DB().QueryRowContext(ctx, "SELECT count(*) FROM harness_events WHERE session_id=?", id).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			desktop := count()
			if desktop == 0 {
				t.Fatal("missing desktop transcript")
			}

			// Let the real worker choose the topic and write the bridge marker.
			d := setupChannelCommandFixture(t, c, ws)
			if _, err := c.bindBotChannel(ctx, d.Instance, true, true, true, home.Revision); err != nil {
				t.Fatal(err)
			}
			body, status := "channel message", "queued"
			switch kind {
			case "help_only":
				body = "/help"
			case "alert_only":
				// Only seed a previous conversation for the outbound alert.
				status = "sent"
			}
			db := c.store.DB()
			if _, err := db.ExecContext(ctx, "INSERT INTO harness_channel_admissions VALUES(?,?,?,?)", d.Instance, d.Account, "sample", harness.ApprovalAuto); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO harness_channel_messages(instance,account,id,conversation,sender,context,text,status,client_id,workspace,created_ms)
VALUES(?,?,'sample',?,?,'context',?,?,'client',?,?)`, d.Instance, d.Account, d.Conversation, d.Sender, body, status, ws, time.Now().UnixMilli()); err != nil {
				t.Fatal(err)
			}
			if kind == "alert_only" {
				if n, err := c.NotifyBotChannelAlert(ctx, "failure", id, "task", 1, "example"); err != nil || n != 1 {
					t.Fatal("alert queue", n, err)
				}
			}
			deadline := time.Now().Add(15 * time.Second)
			for {
				var sent bool
				if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM harness_channel_messages
WHERE instance=? AND account=? AND session_id=? AND bot_bridged=1 AND status='sent')`, d.Instance, d.Account, id).Scan(&sent); err != nil {
					t.Fatal(err)
				}
				if sent {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("bridge message not delivered")
				}
				time.Sleep(50 * time.Millisecond)
			}
			before := count()
			if kind != "help_only" && kind != "alert_only" && before <= desktop {
				t.Fatal("missing inbound turn")
			}
			if kind == "past_unbound" {
				home, err = c.service.NewPersonalTopic(ctx, ws, harness.ApprovalAuto, home.Revision)
				if err != nil || len(home.PastSessions) != 1 || home.PastSessions[0].SessionID != id {
					t.Fatal(home, err)
				}
				if _, err := c.ManageLocal(ctx, localManagementFields("personal.channel.unbind", map[string]string{"instance": d.Instance})); err != nil {
					t.Fatal(err)
				}
			}
			deleteReq := localManagementFields("channel.session.delete", map[string]string{"id": d.Instance, "account": d.Account, "session_id": id})
			clearHistory := func() {
				t.Helper()
				value, err := c.ManageLocal(ctx, deleteReq)
				result, _ := value.(map[string]bool)
				if release, present := result["release_local"]; err != nil || !present || release {
					t.Fatal("unexpected channel deletion response", value, err)
				}
			}
			clearHistory()
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
			c, err = Open(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			if page, err := c.channels.SessionMessages(ctx, d.Instance, d.Account, id, 0); err != nil || len(page.Items) != 0 {
				t.Fatal("channel history still visible", page, err)
			}
			clearHistory() // A retry after a lost response must also preserve the local copy.
			after, err := c.service.Store.PersonalHome(ctx)
			if err != nil || after.State != "ready" || after.Revision != home.Revision || after.MainSessionID != home.MainSessionID || count() != before {
				t.Fatal("lost Bot topic or transcript on restart", after, err)
			}
			if kind == "past_unbound" {
				if len(after.PastSessions) != 1 || after.PastSessions[0].SessionID != id {
					t.Fatal("lost past topic", after)
				}
				if alreadyDeleted, err := c.service.DeletePersonalTopic(ctx, id, after.Revision); err != nil || alreadyDeleted || count() != 0 {
					t.Fatal("explicit topic deletion failed", alreadyDeleted, err)
				}
			}
		})
	}
}
