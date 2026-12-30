package deerflow

import (
	"context"
	"encoding/json"
	"io"
	"sync"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/internal/automation"
)

const (
	scheduleWatchSubscriberBuffer = 256
	scheduleWatchHeartbeat        = 30 * time.Second
)

var (
	scheduleWatchResyncFrame    = []byte("{\"kind\":\"resync_needed\"}\n")
	scheduleWatchHeartbeatFrame = []byte("{\"kind\":\"heartbeat\"}\n")
)

// scheduleEventBroker fans out read-only, sanitized schedule lifecycle,
// progress, and live execution events to local DFACP/1 WATCH subscribers
// without ever blocking model runs or the scheduler loop.
type scheduleEventBroker struct {
	mu          sync.Mutex
	subscribers map[chan []byte]struct{}
}

func newScheduleEventBroker() *scheduleEventBroker {
	return &scheduleEventBroker{
		subscribers: make(map[chan []byte]struct{}),
	}
}

func (b *scheduleEventBroker) subscribe() (chan []byte, func()) {
	ch := make(chan []byte, scheduleWatchSubscriberBuffer)
	b.mu.Lock()
	b.subscribers[ch] = struct{}{}
	b.mu.Unlock()
	return ch, func() {
		b.mu.Lock()
		delete(b.subscribers, ch)
		b.mu.Unlock()
	}
}

func (b *scheduleEventBroker) Publish(payload map[string]any) {
	if b == nil {
		return
	}
	b.mu.Lock()
	if len(b.subscribers) == 0 {
		b.mu.Unlock()
		return
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		b.mu.Unlock()
		return
	}
	frame := append(raw, '\n')
	for ch := range b.subscribers {
		select {
		case ch <- frame:
		default:
			// Drop one oldest event and enqueue a resync signal so slow
			// consumers never stall background execution.
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- scheduleWatchResyncFrame:
			default:
			}
		}
	}
	b.mu.Unlock()
}

func (c *Client) publishScheduleLifecycleEvent(ev automation.ScheduleEvent) {
	if c == nil || c.scheduleEvents == nil {
		return
	}
	payload := map[string]any{"kind": ev.Kind}
	if ev.ScheduleID != "" {
		payload["schedule_id"] = ev.ScheduleID
	}
	if ev.OccurrenceID != "" {
		payload["occurrence_id"] = ev.OccurrenceID
	}
	if ev.Status != "" {
		payload["status"] = ev.Status
	}
	if ev.TriageState != "" {
		payload["triage_state"] = ev.TriageState
	}
	if ev.Phase != "" {
		payload["phase"] = ev.Phase
	}
	if ev.CurrentTool != "" {
		payload["current_tool"] = ev.CurrentTool
	}
	if ev.ToolCalls > 0 {
		payload["tool_calls"] = ev.ToolCalls
	}
	if ev.StartedMS > 0 {
		payload["started_ms"] = ev.StartedMS
	}
	if ev.FinishedMS > 0 {
		payload["finished_ms"] = ev.FinishedMS
	}
	if ev.DesktopDeliveryReady {
		payload["desktop_delivery_ready"] = true
	}
	if (ev.Kind == "schedule_changed" || ev.Kind == "occurrence_finished") && c.scheduler != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		unread, err := c.scheduler.UnreadCount(ctx)
		cancel()
		if err == nil {
			payload["unread_count"] = unread
		}
	}
	c.scheduleEvents.Publish(payload)
}

func (c *Client) publishLiveOccurrenceEvent(scheduleID, occurrenceID string, view ScheduleEventView) {
	if c == nil || c.scheduleEvents == nil || occurrenceID == "" {
		return
	}
	c.scheduleEvents.Publish(map[string]any{
		"kind":          "occurrence_event",
		"schedule_id":   scheduleID,
		"occurrence_id": occurrenceID,
		"event":         view,
	})
}

// ServeScheduleWatch streams NDJSON schedule lifecycle, progress, and live
// read-only execution events to an authenticated DFACP/1 WATCH client.
func (c *Client) ServeScheduleWatch(ctx context.Context, out io.Writer) error {
	if c == nil || c.scheduleEvents == nil {
		return nil
	}
	ch, unsubscribe := c.scheduleEvents.subscribe()
	defer unsubscribe()

	connected := map[string]any{"kind": "connected"}
	if c.scheduler != nil {
		qctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		if unread, err := c.scheduler.UnreadCount(qctx); err == nil {
			connected["unread_count"] = unread
		}
		cancel()
	}
	if raw, err := json.Marshal(connected); err == nil {
		if _, err := out.Write(append(raw, '\n')); err != nil {
			return err
		}
	}

	heartbeat := time.NewTicker(scheduleWatchHeartbeat)
	defer heartbeat.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case frame := <-ch:
			if _, err := out.Write(frame); err != nil {
				return err
			}
		case <-heartbeat.C:
			if _, err := out.Write(scheduleWatchHeartbeatFrame); err != nil {
				return err
			}
		}
	}
}
