package deerflow

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/automation"
	"github.com/omengye/deerflow-acp/go-harness/internal/channels"
	"github.com/omengye/deerflow-acp/go-harness/internal/localhost"
	"github.com/omengye/deerflow-acp/go-harness/internal/session"
)

// scheduleDelivery is the stable Buzz adapter protocol shape of one pull row.
type scheduleDelivery = channels.PullDelivery

// buzzChannel is the outbox instance used by the external Buzz adapter.
const (
	buzzChannel    = "buzz"
	desktopChannel = "desktop"
	desktopAccount = "local"
)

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
		return channels.EnqueueDesktopNotificationTx(ctx, tx, spec, occ)
	default:
		return c.channels.EnqueueNotificationTx(ctx, tx, spec, occ)
	}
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
		return map[string]any{"items": items}, nil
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
	entries := make([]*automation.Occurrence, 0, len(items))
	for i := range items {
		entries = append(entries, &items[i])
	}
	return items, c.scheduleNotifications(ctx, entries)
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
	return items, c.scheduleNotifications(ctx, entries)
}
