package adapter

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/nbd-wtf/go-nostr"
)

type testDMStream struct {
	conn *relayConn
	id   string
}

func TestInboxRecoversClaimedReceiptBeforeReleasingPrompt(t *testing.T) {
	a, agent := offlineApp(t)
	ctx := context.Background()
	msg := testMessage(t, "a", 10)
	if _, err := a.State.EnqueueAndAdvance(ctx, msg.Channel, 10, []Message{msg}, "thread"); err != nil {
		t.Fatal(err)
	}
	// Simulate exit after submitting the reaction, before waking the model.
	if claimed, err := a.State.ClaimAcknowledgement(ctx, msg.ID); err != nil || !claimed {
		t.Fatal(claimed, err)
	}
	ready, err := a.State.pending(readyForModel)
	if err != nil || len(ready) != 0 {
		t.Fatal("prompt admitted ahead of its receipt", err)
	}
	r := subscriptionInbox{app: a, tasks: make(chan struct{}, 1)}
	a.Buzz.runner = func(_ context.Context, args []string, _ string, _ bool, _ io.Writer, _ int64) ([]byte, error) {
		if args[0] != "messages" || args[1] != "send" {
			t.Fatal("replayed an uncertain receipt", args[:2])
		}
		return json.Marshal(map[string]any{"accepted": true, "event_id": strings.Repeat("c", 64)})
	}
	waiting, err := a.State.pending(awaitingReceipt)
	if err != nil || len(waiting) != 1 {
		t.Fatal("missing recoverable receipt", err)
	}
	if err := r.finishReceipts(ctx, waiting); err != nil {
		t.Fatal(err)
	}
	ready, err = a.State.pending(readyForModel)
	if err != nil || len(ready) != 1 {
		t.Fatal("recovered prompt missing", err)
	}
	if err := a.processMessages(ctx, ready); err != nil || agent.prompts != 1 {
		t.Fatal(agent.prompts, err)
	}
}

func TestFirstDiscoveredDMSkipsHistoryAndAdmitsFirstNewMessage(t *testing.T) {
	a, _ := offlineApp(t)
	old := testMessage(t, "a", 99)
	first := testMessage(t, "b", 100)
	ch := Channel{ID: "new-dm", DM: true}
	old.Channel, first.Channel = ch.ID, ch.ID
	a.Buzz.runner = func(_ context.Context, _ []string, _ string, _ bool, _ io.Writer, _ int64) ([]byte, error) {
		return json.Marshal([]Message{first, old})
	}
	start := int64(100)
	for round := 0; round < 2; round++ {
		ids, err := a.pollChannel(context.Background(), ch, &start)
		if err != nil || (round == 0 && (len(ids) != 1 || ids[0] != first.ID)) || (round == 1 && len(ids) != 0) {
			t.Fatal("initial discovery lost or replayed a message", round, ids, err)
		}
	}
}

func startDMRelay(t *testing.T, dm, agent string, live chan<- testDMStream, offline *atomic.Bool) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if offline.Load() {
			http.Error(w, "offline", http.StatusServiceUnavailable)
			return
		}
		ws, err := websocket.Accept(w, req, nil)
		if err != nil {
			return
		}
		c := &relayConn{ws}
		defer c.CloseNow()
		ctx := req.Context()
		if c.writeFrame(ctx, []any{"AUTH", "test-challenge"}) != nil {
			return
		}
		auth, err := c.read(ctx)
		var event nostr.Event
		if err != nil || len(auth) != 2 || string(auth[0]) != `"AUTH"` || json.Unmarshal(auth[1], &event) != nil || event.Kind != 22242 || event.PubKey != agent || !signedEvent(&event) || !event.Tags.ContainsAny("challenge", []string{"test-challenge"}) {
			t.Error("invalid relay authentication")
			return
		}
		if c.writeFrame(ctx, []any{"OK", event.ID, true, ""}) != nil {
			return
		}
		var dmSub string
		for range 2 {
			frame, err := c.read(ctx)
			var id string
			var filter struct {
				Channels   []string `json:"#h"`
				Recipients []string `json:"#p"`
				Kinds      []int    `json:"kinds"`
				Limit      *int     `json:"limit"`
			}
			if err != nil || len(frame) != 3 || string(frame[0]) != `"REQ"` || json.Unmarshal(frame[1], &id) != nil || json.Unmarshal(frame[2], &filter) != nil || filter.Limit == nil || *filter.Limit != 0 {
				t.Error("invalid live subscription")
				return
			}
			if len(filter.Channels) == 1 && filter.Channels[0] == dm && len(filter.Kinds) == 1 && filter.Kinds[0] == 9 {
				dmSub = id
			} else if len(filter.Recipients) != 1 || filter.Recipients[0] != agent {
				t.Error("unexpected subscription scope")
				return
			}
			if c.writeFrame(ctx, []any{"EOSE", id}) != nil {
				return
			}
		}
		if dmSub == "" {
			t.Error("private conversation was not subscribed")
			return
		}
		live <- testDMStream{c, dmSub}
		for {
			if _, err := c.read(ctx); err != nil {
				return
			}
		}
	}))
}

func TestRealtimeDMReceiptWhileModelBusyAndRecovery(t *testing.T) {
	const dm = "original-dm"
	a, agent := offlineApp(t)
	live := make(chan testDMStream, 1)
	var offline atomic.Bool
	relay := startDMRelay(t, dm, a.Config.Buzz.AgentPubkey, live, &offline)
	defer relay.Close()
	a.Config.Buzz.RelayURL = relay.URL
	a.Config.Buzz.Channels = nil
	a.Config.Buzz.IncludeDMs = true
	a.Config.Adapter.PollInterval = .1
	a.Buzz.Config = a.Config
	now := time.Now().Unix()
	newEvent := func(content, channel string, created int64) nostr.Event {
		e := nostr.Event{Kind: 9, Content: content, CreatedAt: nostr.Timestamp(created), Tags: nostr.Tags{{"h", channel}}}
		if err := e.Sign(ownerSecret); err != nil {
			t.Fatal(err)
		}
		return e
	}
	first := newEvent("first", dm, now+3)
	second := newEvent("second", dm, now+5)
	gap := newEvent("missed during disconnect", dm, now+1)
	wrongChannel := newEvent("other", "different-dm", now)
	badSignature := newEvent("unsigned", dm, now)
	badSignature.Sig = strings.Repeat("0", 128)
	ctx, cancel := context.WithCancel(context.Background())
	acks := make(chan string, 12)
	replies := make(chan string, 12)
	prompts := make(chan struct{}, 12)
	finishAck := make(chan struct{})
	finishModel := make(chan struct{})
	var turns atomic.Int32
	agent.onCall = func(op string) {
		if op == "prompt" {
			prompts <- struct{}{}
			if turns.Add(1) == 1 {
				select {
				case <-finishModel:
				case <-ctx.Done():
				}
			}
		}
	}
	a.Buzz.runner = func(cmdCtx context.Context, args []string, _ string, _ bool, _ io.Writer, _ int64) ([]byte, error) {
		switch args[0] + " " + args[1] {
		case "dms list":
			return json.Marshal([]map[string]string{{"dm_id": dm}})
		case "messages get":
			history := []nostr.Event{}
			if offline.Load() {
				var since int64
				for i, v := range args {
					if v == "--since" {
						since, _ = strconv.ParseInt(args[i+1], 10, 64)
					}
				}
				for _, event := range []nostr.Event{second, first, gap} {
					if int64(event.CreatedAt) >= since {
						history = append(history, event)
					}
				}
			}
			return json.Marshal(history)
		case "reactions add":
			acks <- args[3]
			if args[3] == first.ID {
				select {
				case <-finishAck:
				case <-cmdCtx.Done():
					return nil, cmdCtx.Err()
				}
			}
			return []byte(`{"accepted":true}`), nil
		case "messages send":
			replies <- args[5]
			return json.Marshal(map[string]any{"accepted": true, "event_id": strings.Repeat("c", 64)})
		default:
			t.Errorf("unexpected CLI call %s %s", args[0], args[1])
			return nil, context.Canceled
		}
	}
	done := make(chan struct{})
	go func() { defer close(done); _ = a.runSubscriptionInbox(ctx, now-10) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(4 * time.Second):
			t.Error("receiver did not stop")
		}
	}()
	var stream testDMStream
	select {
	case stream = <-live:
	case <-time.After(4 * time.Second):
		t.Fatal("no authenticated subscription")
	}
	publish := func(e nostr.Event) {
		t.Helper()
		if err := stream.conn.writeFrame(ctx, []any{"EVENT", stream.id, e}); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(events <-chan string, id string) {
		t.Helper()
		select {
		case actual := <-events:
			if actual != id {
				t.Fatalf("unexpected event %s; wanted %s", actual, id)
			}
		case <-time.After(4 * time.Second):
			t.Fatal("timed out waiting for event", id)
		}
	}
	publish(wrongChannel)
	publish(badSignature)
	publish(first)
	publish(first)
	expect(acks, first.ID)
	select {
	case <-prompts:
		t.Fatal("model started before the receipt finished")
	default:
	}
	close(finishAck)
	select {
	case <-prompts:
	case <-time.After(4 * time.Second):
		t.Fatal("first model turn did not start")
	}
	publish(second)
	expect(acks, second.ID)
	close(finishModel)
	expect(replies, first.ID)
	expect(replies, second.ID)
	cursor, _, err := a.State.Cursor(dm)
	if err != nil || cursor >= int64(gap.CreatedAt) {
		t.Fatal("live messages skipped the recovery cursor", cursor, err)
	}
	offline.Store(true)
	_ = stream.conn.CloseNow()
	expect(acks, gap.ID)
	expect(replies, gap.ID)
	cancel()
	<-done
	counts, err := a.State.Counts()
	if err != nil || counts["done"] != 3 || turns.Load() != 3 || len(acks) != 0 || len(replies) != 0 {
		t.Fatal("duplicate or missing work", counts, turns.Load(), err)
	}
}
