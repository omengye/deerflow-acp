package deerflow

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/automation"
	"github.com/omengye/deerflow-acp/go-harness/internal/channels"
	"github.com/omengye/deerflow-acp/go-harness/internal/localhost"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
	"github.com/omengye/deerflow-acp/go-harness/internal/session"
)

// scheduleDelivery is the stable Buzz adapter protocol shape of one pull row.
type scheduleDelivery = channels.PullDelivery

// buzzChannel is the outbox instance used by the external Buzz adapter.
const (
	buzzChannel            = "buzz"
	desktopChannel         = "desktop"
	desktopAccount         = "local"
	desktopBotConversation = "bot_current"
)

func (c *Client) isBotSession(ctx context.Context, sessionID string) bool {
	if c == nil || c.service == nil || c.service.Store == nil || sessionID == "" {
		return false
	}
	home, err := c.service.Store.PersonalHome(ctx)
	if err != nil {
		return false
	}
	if home.MainSessionID != "" && home.MainSessionID == sessionID {
		return true
	}
	for _, past := range home.PastSessions {
		if past.SessionID == sessionID {
			return true
		}
	}
	return false
}

// Every channel shares one scheduled-notification outbox. Plugin channels are
// pushed by the channel worker; Buzz and Desktop are pulled via local management.
func (c *Client) enqueueScheduleNotification(ctx context.Context, tx *sql.Tx, spec automation.Spec, occ automation.Occurrence) error {
	if spec.Notify == nil {
		return nil
	}
	switch spec.Notify.Channel {
	case buzzChannel:
		if spec.Source == nil {
			return errors.New("Buzz delivery requires a trusted schedule source")
		}
		return channels.EnqueuePullNotificationTx(ctx, tx, spec, occ)
	case desktopChannel:
		if err := channels.EnqueueDesktopNotificationTx(ctx, tx, spec, occ); err != nil {
			return err
		}
		return c.recordScheduleResultEventTx(ctx, tx, spec, occ)
	default:
		return c.channels.EnqueueNotificationTx(ctx, tx, spec, occ)
	}
}

// recordScheduleResultEventTx writes or updates a server-authored schedule_result
// event inside the target desktop/Bot session's harness_events so the result
// survives desktop reloads and offline runs without taking a foreground lease.
func (c *Client) recordScheduleResultEventTx(ctx context.Context, tx *sql.Tx, spec automation.Spec, occ automation.Occurrence) error {
	if spec.Notify == nil || spec.Notify.Channel != desktopChannel {
		return nil
	}
	var targetSessionID string
	switch spec.Notify.Conversation {
	case "", "desktop":
		return nil
	case desktopBotConversation:
		var hasMeta bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='harness_node_meta')`).Scan(&hasMeta); err != nil || !hasMeta {
			return err
		}
		err := tx.QueryRowContext(ctx, `SELECT COALESCE(json_extract(value,'$.main_session_id'),'') FROM harness_node_meta WHERE key='personal.home.v1'`).Scan(&targetSessionID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
	default:
		targetSessionID = spec.Notify.Conversation
	}
	targetSessionID = strings.TrimSpace(targetSessionID)
	if targetSessionID == "" || targetSessionID == occ.Outcome.SessionID {
		return nil
	}
	var hasEvents bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='harness_events')`).Scan(&hasEvents); err != nil || !hasEvents {
		return err
	}
	var sessionExists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM harness_sessions WHERE id=?)`, targetSessionID).Scan(&sessionExists); err != nil || !sessionExists {
		return err
	}
	dueStr := ""
	if !occ.Due.IsZero() {
		dueStr = occ.Due.UTC().Format(time.RFC3339)
	}
	runID := "schedule-" + occ.ID
	ev := harness.RunEvent{
		SessionID: targetSessionID,
		RunID:     runID,
		Kind:      "schedule_result",
		Text:      automation.NotificationText(spec, occ),
		Schedule: &harness.ScheduleResultMeta{
			ScheduleID:      spec.ID,
			ScheduleName:    spec.Name,
			OccurrenceID:    occ.ID,
			RunSessionID:    occ.Outcome.SessionID,
			Status:          occ.Outcome.Status,
			Trigger:         occ.Trigger,
			Due:             dueStr,
			AttentionReason: occ.Outcome.AttentionReason,
		},
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	var existingSeq int64
	err = tx.QueryRowContext(ctx, `SELECT sequence FROM harness_events WHERE session_id=? AND run_id=? ORDER BY sequence DESC LIMIT 1`, targetSessionID, runID).Scan(&existingSeq)
	if err == nil && existingSeq > 0 {
		_, err = tx.ExecContext(ctx, `UPDATE harness_events SET event=? WHERE sequence=?`, raw, existingSeq)
		return err
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO harness_events(session_id,run_id,event) VALUES(?,?,?)`, targetSessionID, runID, raw)
	return err
}

// recentBotSchedulePrompt returns a compact, credential-masked summary of
// recent scheduled occurrences relevant to the Bot session so the foreground
// model can answer follow-ups without manual copy-paste.
func (c *Client) recentBotSchedulePrompt(ctx context.Context) string {
	if c == nil || c.scheduler == nil || c.service == nil || c.service.Store == nil {
		return ""
	}
	home, err := c.service.Store.PersonalHome(ctx)
	if err != nil {
		return ""
	}
	sessionIDs := make([]string, 0, 1+len(home.PastSessions))
	if home.MainSessionID != "" {
		sessionIDs = append(sessionIDs, home.MainSessionID)
	}
	for i, past := range home.PastSessions {
		if i >= 10 {
			break
		}
		if past.SessionID != "" {
			sessionIDs = append(sessionIDs, past.SessionID)
		}
	}
	items, err := c.scheduler.RecentForBot(ctx, sessionIDs, time.Now().Add(-24*time.Hour), 3)
	if err != nil || len(items) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\nRecent scheduled task results (last 24h, server-recorded):\n")
	for _, occ := range items {
		name := strings.TrimSpace(occ.ScheduleName)
		if name == "" {
			name = occ.ScheduleID
		}
		name = boundScheduleText(secrets.Mask(strings.ReplaceAll(name, "\n", " ")), 80)
		when := occ.Due.UTC().Format(time.RFC3339)
		if occ.FinishedMS > 0 {
			when = time.UnixMilli(occ.FinishedMS).UTC().Format(time.RFC3339)
		}
		gist := strings.TrimSpace(occ.Outcome.Text)
		if gist == "" && occ.Outcome.AttentionReason != "" {
			gist = occ.Outcome.AttentionReason
		}
		gist = strings.Join(strings.Fields(secrets.Mask(gist)), " ")
		gist = boundScheduleText(gist, 220)
		fmt.Fprintf(&b, "- [%s] (status=%s, at=%s, occurrence=%s", name, occ.Outcome.Status, when, occ.ID)
		if occ.Outcome.SessionID != "" {
			fmt.Fprintf(&b, ", run_session=%s", occ.Outcome.SessionID)
		}
		if occ.Outcome.AttentionReason != "" {
			fmt.Fprintf(&b, ", reason=%s", boundScheduleText(secrets.Mask(occ.Outcome.AttentionReason), 80))
		}
		if gist != "" {
			fmt.Fprintf(&b, "): %s\n", gist)
		} else {
			b.WriteString(")\n")
		}
	}
	b.WriteString("Use schedule_list/schedule_history if the user asks for more details about a scheduled task or wants to modify one.\n")
	return b.String()
}

func (c *Client) canNotifySchedule(target *automation.NotificationTarget) bool {
	if target == nil {
		return false
	}
	if target.Channel == desktopChannel {
		return (target.Account == "" || target.Account == desktopAccount) &&
			target.Conversation != "" &&
			(target.Sender == "" || target.Sender == desktopChannel)
	}
	return c.channels.CanNotify(target)
}

func (c *Client) managementDesktopScheduleDelivery(ctx context.Context, r localhost.ManagementRequest) (any, error) {
	switch r.Operation {
	case "schedule.desktop.poll":
		var in struct {
			Limit int `json:"limit"`
		}
		if err := decodeManagement(r, &in, "limit"); err != nil {
			return nil, err
		}
		if in.Limit < 0 || in.Limit > 100 {
			return nil, managementInvalid("limit must be between 0 and 100")
		}
		items, err := c.channels.DesktopPending(ctx, in.Limit)
		if err != nil {
			return nil, err
		}
		var botMain string
		var botLoaded bool
		for i := range items {
			if items[i].TargetRoute != desktopBotConversation {
				continue
			}
			if !botLoaded {
				botLoaded = true
				if c.service != nil && c.service.Store != nil {
					if home, homeErr := c.service.Store.PersonalHome(ctx); homeErr == nil && home.State == "ready" {
						botMain = home.MainSessionID
					}
				}
			}
			items[i].SourceSessionID = botMain
		}
		unread, _ := c.scheduler.UnreadCount(ctx)
		return map[string]any{"items": items, "unread_count": unread}, nil
	case "schedule.desktop.ack":
		var in struct {
			IDs      []string `json:"ids"`
			MarkRead bool     `json:"mark_read"`
		}
		if err := decodeManagement(r, &in, "ids", "mark_read"); err != nil {
			return nil, err
		}
		if len(in.IDs) < 1 || len(in.IDs) > 100 {
			return nil, managementInvalid("ids must contain 1..100 occurrence IDs")
		}
		for _, id := range in.IDs {
			if id == "" || len(id) > 256 || strings.TrimSpace(id) != id {
				return nil, managementInvalid("invalid occurrence id")
			}
		}
		if err := c.channels.DesktopAck(ctx, in.IDs); err != nil {
			return nil, scheduleManagementError(err)
		}
		if in.MarkRead {
			for _, id := range in.IDs {
				if err := c.scheduler.Acknowledge(ctx, id); err != nil && !errors.Is(err, sql.ErrNoRows) {
					return nil, err
				}
			}
		}
		return map[string]any{"acked": true}, nil
	default:
		return nil, managementInvalid("unknown desktop schedule delivery operation")
	}
}

// managementScheduleDelivery is the local-only Buzz adapter facade over the
// shared outbox. Authorization is rechecked against the pinned source.
func (c *Client) managementScheduleDelivery(ctx context.Context, r localhost.ManagementRequest) (any, error) {
	var in struct {
		Account   string `json:"account"`
		Workspace string `json:"workspace"`
		ID        string `json:"id"`
		Status    string `json:"status"`
	}
	if err := decodeManagement(r, &in, "account", "workspace", "id", "status"); err != nil {
		return nil, err
	}
	workspace, err := session.NormalizeWorkspace(in.Workspace)
	if err != nil {
		return nil, managementInvalid("choose an existing workspace directory")
	}
	in.Workspace = workspace
	if r.Operation == "schedule.buzz.poll" {
		pending, err := c.channels.PullPending(ctx, buzzChannel, in.Account, in.Workspace, 200)
		if err != nil {
			return nil, err
		}
		out := []scheduleDelivery{}
		for _, v := range pending {
			if c.authorizeScheduleSource(ctx, v.Source, true) == nil {
				out = append(out, v)
			} else if err = c.channels.PullBlock(ctx, buzzChannel, in.Account, v.ID); err != nil {
				return nil, err
			}
			if len(out) >= 20 {
				break
			}
		}
		return out, nil
	}
	v, err := c.channels.PullGet(ctx, buzzChannel, in.Account, in.Workspace, in.ID)
	if err != nil {
		return nil, err
	}
	if v.Target.Account != in.Account || v.Source.Workspace != in.Workspace {
		return nil, harness.ErrPermissionDenied
	}
	if err = c.authorizeScheduleSource(ctx, v.Source, true); err != nil {
		return nil, err
	}
	switch r.Operation {
	case "schedule.buzz.claim":
		if v.Status != "ready" {
			return nil, automation.ErrConflict
		}
		if err = c.channels.PullClaim(ctx, buzzChannel, in.Account, in.ID); err != nil {
			return nil, err
		}
		v.Status = "sending"
		return v, nil
	case "schedule.buzz.ack":
		err = c.channels.PullAck(ctx, buzzChannel, in.Account, in.ID, in.Status)
		return map[string]any{"saved": err == nil}, err
	default:
		return nil, managementInvalid("unknown schedule source operation")
	}
}

// One bounded read enriches visible receipts; render paths never perform I/O.
func (c *Client) scheduleNotifications(ctx context.Context, entries []*automation.Occurrence) error {
	if len(entries) == 0 {
		return nil
	}
	ids, lookup := make([]string, 0, len(entries)), map[string]*automation.Occurrence{}
	for _, entry := range entries {
		if entry != nil {
			ids = append(ids, entry.ID)
			lookup[entry.ID] = entry
		}
	}
	if len(ids) == 0 {
		return nil
	}
	// A recorded outbox state supersedes the scheduler-side admission note.
	states, err := c.channels.ScheduleDeliveryStates(ctx, ids)
	if err != nil {
		return err
	}
	for id, status := range states {
		lookup[id].Notification = status
	}
	return nil
}

func (c *Client) scheduleHistory(ctx context.Context, id string) ([]automation.Occurrence, error) {
	items, err := c.scheduler.History(ctx, id)
	if err != nil {
		return nil, err
	}
	return items, c.enrichScheduleOccurrences(ctx, items)
}

func (c *Client) enrichScheduleOccurrences(ctx context.Context, items []automation.Occurrence) error {
	entries := make([]*automation.Occurrence, 0, len(items))
	for i := range items {
		entries = append(entries, &items[i])
	}
	if err := c.scheduleNotifications(ctx, entries); err != nil {
		return err
	}
	return c.enrichOccurrenceApprovals(ctx, entries)
}

func (c *Client) scheduleList(ctx context.Context) ([]automation.Schedule, error) {
	items, err := c.scheduler.List(ctx)
	if err != nil {
		return nil, err
	}
	entries := make([]*automation.Occurrence, 0, len(items))
	for i := range items {
		entries = append(entries, items[i].Last)
	}
	if err := c.scheduleNotifications(ctx, entries); err != nil {
		return nil, err
	}
	return items, c.enrichOccurrenceApprovals(ctx, entries)
}

func (c *Client) scheduleInbox(ctx context.Context, limit int) ([]automation.Occurrence, map[string]int, error) {
	items, counts, err := c.scheduler.Inbox(ctx, limit)
	if err != nil {
		return nil, nil, err
	}
	return items, counts, c.enrichScheduleOccurrences(ctx, items)
}
