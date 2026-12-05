package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
	"time"

	"github.com/nbd-wtf/go-nostr"
)

func (r *subscriptionInbox) maintainStream(ctx context.Context, channels []Channel) {
	delay := time.Second
	for ctx.Err() == nil {
		err := r.stream(ctx, channels)
		wasLive := r.live.Swap(false)
		if ctx.Err() != nil {
			return
		}
		if wasLive {
			wake(r.repair)
			delay = time.Second
		}
		slog.Warn("Buzz realtime connection unavailable; using history polling", "category", category(err), "retry_in", delay)
		if sleep(ctx, delay) != nil {
			return
		}
		delay = min(2*delay, time.Minute)
	}
}

func (r *subscriptionInbox) stream(parent context.Context, channels []Channel) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	setup, stopSetup := context.WithTimeout(ctx, min(seconds(r.app.Config.Buzz.Timeout), 30*time.Second))
	defer stopSetup()
	conn, err := dialRelay(setup, r.app.Config)
	if err != nil {
		return err
	}
	defer conn.CloseNow()
	pingDone := make(chan struct{})
	go func() {
		defer close(pingDone)
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				pingCtx, stop := context.WithTimeout(ctx, 10*time.Second)
				err := conn.Ping(pingCtx)
				stop()
				if err != nil {
					cancel()
					return
				}
			}
		}
	}()
	defer func() { cancel(); <-pingDone }()

	const members = "buzz-membership"
	subs := make(map[string]Channel, len(channels))
	pending := make(map[string]bool, len(channels))
	discoverMembership := r.app.Config.Buzz.AutoDiscover || r.app.Config.Buzz.IncludeDMs
	membershipReady := false
	for i, ch := range channels {
		id := "buzz-channel-" + strconv.Itoa(i)
		filter := map[string]any{"#h": []string{ch.ID}, "kinds": r.app.Config.Buzz.MessageKinds, "limit": 0}
		if err := conn.writeFrame(setup, []any{"REQ", id, filter}); err != nil {
			return err
		}
		subs[id] = ch
		pending[id] = true
	}
	if discoverMembership {
		filter := map[string]any{"#p": []string{r.app.Config.Buzz.AgentPubkey}, "kinds": []int{44100, 44101}, "limit": 0}
		if err := conn.writeFrame(setup, []any{"REQ", members, filter}); err != nil {
			return err
		}
		if len(channels) == 0 {
			pending[members] = true
		}
	}
	announced := false
	for {
		readCtx := ctx
		if len(pending) > 0 {
			readCtx = setup
		} else if !announced {
			announced = true
			r.live.Store(true)
			wake(r.repair)
			slog.Info("Buzz realtime subscriptions ready", "channels", len(channels))
		}
		frame, err := conn.read(readCtx)
		if err != nil {
			return err
		}
		var kind, id string
		if len(frame) < 2 || json.Unmarshal(frame[0], &kind) != nil || json.Unmarshal(frame[1], &id) != nil {
			continue
		}
		channel, known := subs[id]
		if !known && (id != members || !discoverMembership) {
			continue
		}
		switch kind {
		case "EOSE":
			delete(pending, id)
			if id == members {
				membershipReady = true
			}
		case "CLOSED":
			if id == members && len(channels) > 0 {
				continue
			}
			return errors.New("message subscription closed by relay")
		case "EVENT":
			// The paginated scan owns history, including any overlap before EOSE.
			if pending[id] || len(frame) != 3 {
				continue
			}
			if id == members {
				var event nostr.Event
				if membershipReady && json.Unmarshal(frame[2], &event) == nil && (event.Kind == 44100 || event.Kind == 44101) && event.Tags.ContainsAny("p", []string{r.app.Config.Buzz.AgentPubkey}) && signedEvent(&event) {
					wake(r.discover)
				}
				continue
			}
			if err := r.admitLive(ctx, channel, frame[2]); err != nil {
				return err
			}
		}
	}
}

func signedEvent(event *nostr.Event) bool {
	if event.ID != event.GetID() {
		return false
	}
	valid, err := event.CheckSignature()
	return err == nil && valid
}

func (r *subscriptionInbox) admitLive(ctx context.Context, channel Channel, raw json.RawMessage) error {
	received := time.Now()
	var event nostr.Event
	if json.Unmarshal(raw, &event) != nil || event.CreatedAt < 0 || !hexID(event.ID) || !hexID(event.PubKey) {
		return nil
	}
	m := Message{Channel: channel.ID, DM: channel.DM, ID: event.ID, Author: event.PubKey, Created: int64(event.CreatedAt), Kind: event.Kind, Content: event.Content}
	m.Tags = make([][]string, len(event.Tags))
	found := false
	for i, tag := range event.Tags {
		m.Tags[i] = tag
		if len(tag) > 0 && tag[0] == "h" {
			if len(tag) < 2 || tag[1] != channel.ID {
				return nil
			}
			found = true
		}
	}
	if !found || !r.app.Config.eligible(m) || !signedEvent(&event) {
		return nil
	}
	admitted, err := r.app.State.enqueue(ctx, channel.ID, nil, []Message{r.app.admittedMessage(m)}, r.app.Config.Adapter.SessionScope)
	if err != nil {
		return err
	}
	if len(admitted) > 0 {
		slog.Info("Buzz message admitted", "source", "websocket", "event_id", m.ID, "created_at", m.Created, "received_at", received)
		wake(r.receipts)
	}
	return nil
}
