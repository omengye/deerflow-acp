package agent_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/acp/protocol"
)

func checkUserMessageID(t *testing.T, raw json.RawMessage, want string) {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	id, present := fields["userMessageId"]
	var got string
	if present != (want != "") || (present && json.Unmarshal(id, &got) != nil) || got != want {
		t.Fatalf("userMessageId=%s, want %q in %s", id, want, raw)
	}
}

func TestV1PromptMessageIDReplay(t *testing.T) {
	f := newFixture(t, engineFunc(func(context.Context, harness.RunRequest, harness.EventHandler, harness.PermissionHandler) (harness.RunResult, error) {
		return harness.RunResult{StopReason: "end_turn"}, nil
	}))
	c := connect(t, f.service)
	c.initialize(t)
	sid := c.newSession(t, f.cwd)
	const paseoID = "draft_msg_1234567890123_abcdefghi:initial-message"
	const goalID = "8b8218ee-38ac-40d7-8a07-6742d542e68a"
	params := map[string]any{
		"sessionId": sid,
		"messageId": paseoID,
		"prompt":    []harness.Content{{Type: "text", Text: "hel"}, {Type: "text", Text: "lo"}},
		"_meta":     map[string]any{"deerflow": map[string]string{"promptId": "steering-only"}},
	}
	reply := c.success(t, c.request(t, "session/prompt", params))
	stopReason(t, reply, "end_turn")
	checkUserMessageID(t, reply, paseoID)

	goal := promptParams(sid, "/goal")
	goal["messageId"] = goalID
	id := c.request(t, "session/prompt", goal)
	answer := update(t, c.read(t), sid, "agent_message_chunk")
	checkUserMessageID(t, c.success(t, id), goalID)
	checkUserMessageID(t, c.success(t, c.request(t, "session/prompt", promptParams(sid, "legacy"))), "")
	c.success(t, c.request(t, "session/close", map[string]string{"sessionId": sid}))

	events, err := f.service.Store.History(t.Context(), sid)
	if err != nil || len(events) != 4 {
		t.Fatalf("history: %+v, %v", events, err)
	}
	for _, bridge := range []bool{false, true} {
		reader := connect(t, f.service)
		first, second := paseoID, goalID
		if bridge {
			reader.success(t, reader.request(t, "initialize", map[string]any{"protocolVersion": 1, "clientInfo": map[string]string{"name": "deerflow-acp-v2-backend", "version": "1"}}))
			first, second = events[0].RunID+"/user", events[1].RunID+"/user"
		} else {
			reader.initialize(t)
		}
		load := reader.request(t, "session/load", map[string]any{"sessionId": sid, "cwd": f.cwd, "mcpServers": []any{}})
		for _, want := range []string{first, first, second} {
			if got := update(t, reader.read(t), sid, "user_message_chunk").Update.MessageID; got != want {
				t.Fatalf("bridge=%t: replayed messageId=%q, want %q", bridge, got, want)
			}
		}
		if got := update(t, reader.read(t), sid, "agent_message_chunk").Update.MessageID; got == goalID || got != answer.Update.MessageID {
			t.Fatalf("assistant messageId=%q, original=%q", got, answer.Update.MessageID)
		}
		if got := update(t, reader.read(t), sid, "user_message_chunk").Update.MessageID; got != events[3].RunID+"/user" {
			t.Fatalf("legacy messageId=%q", got)
		}
		reader.success(t, load)
		if bridge {
			lookup := reader.request(t, "_deerflow/lookup_prompt", map[string]string{"sessionId": sid, "idempotencyKey": paseoID})
			if got := reader.success(t, lookup); string(got) != "{}" {
				t.Fatalf("v1 messageId reserved a v2 idempotency key: %s", got)
			}
		}
		reader.success(t, reader.request(t, "session/close", map[string]string{"sessionId": sid}))
	}
}

func TestV1PromptMessageIDValidation(t *testing.T) {
	f := newFixture(t, nil)
	c := connect(t, f.service)
	c.initialize(t)
	sid := c.newSession(t, f.cwd)
	for _, invalid := range []any{nil, 1, true, []string{"id"}, "", " padded", "a\nb", "a\x00b", strings.Repeat("a", 257)} {
		params := promptParams(sid, "/goal")
		params["messageId"] = invalid
		reply := c.response(t, c.request(t, "session/prompt", params))
		if reply.Error == nil || reply.Error.Code != protocol.InvalidParams {
			t.Fatalf("accepted invalid messageId %v: %+v", invalid, reply)
		}
	}
	for _, extra := range []string{`"messageId":"duplicate"`, `"messageID":"alias"`, `"unknown":true`} {
		raw := json.RawMessage(`{"sessionId":"` + sid + `","prompt":[{"type":"text","text":"/goal"}],"messageId":"first",` + extra + `}`)
		reply := c.response(t, c.request(t, "session/prompt", raw))
		if reply.Error == nil || reply.Error.Code != protocol.InvalidParams {
			t.Fatalf("accepted extra prompt field %s: %+v", extra, reply)
		}
	}
	if events, err := f.service.Store.History(t.Context(), sid); err != nil || len(events) != 0 {
		t.Fatalf("invalid input recorded: %+v, %v", events, err)
	}
}

func TestV1PromptMessageIDAcknowledgesOnlyCommittedInput(t *testing.T) {
	f := newFixture(t, engineFunc(func(context.Context, harness.RunRequest, harness.EventHandler, harness.PermissionHandler) (harness.RunResult, error) {
		return harness.RunResult{}, context.Canceled
	}))
	c := connect(t, f.service)
	c.initialize(t)
	sid := c.newSession(t, f.cwd)
	params := promptParams(sid, "cancel")
	params["messageId"] = "cancel-test"

	// Deliver a cancellation before admission without racing the wire reader.
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	result, err := c.agent.Handle(ctx, "session/prompt", raw)
	if err != nil {
		t.Fatal(err)
	}
	before, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	stopReason(t, before, "cancelled")
	checkUserMessageID(t, before, "")

	// The engine cancels only after the input has reached the event log.
	after := c.success(t, c.request(t, "session/prompt", params))
	stopReason(t, after, "cancelled")
	checkUserMessageID(t, after, "cancel-test")
	events, err := f.service.Store.History(t.Context(), sid)
	if err != nil || len(events) != 1 || events[0].UserMessageID != "cancel-test" {
		t.Fatalf("cancelled input history: %+v, %v", events, err)
	}
}
