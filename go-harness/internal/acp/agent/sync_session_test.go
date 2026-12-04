package agent_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestActiveReplaySeparatesLiveMessageProjection(t *testing.T) {
	rest := make(chan struct{})
	f := newFixture(t, engineFunc(func(ctx context.Context, _ harness.RunRequest, emit harness.EventHandler, _ harness.PermissionHandler) (harness.RunResult, error) {
		if err := emit(ctx, harness.RunEvent{Kind: "text_delta", Text: "before"}); err != nil {
			return harness.RunResult{}, err
		}
		select {
		case <-rest:
		case <-ctx.Done():
			return harness.RunResult{}, ctx.Err()
		}
		return harness.RunResult{StopReason: "end_turn"}, emit(ctx, harness.RunEvent{Kind: "text_delta", Text: "after"})
	}))
	c := connect(t, f.service)
	c.success(t, c.request(t, "initialize", map[string]any{"protocolVersion": 1, "clientInfo": map[string]string{"name": "deerflow-acp-v2-backend", "version": "1"}}))
	id := c.newSession(t, f.cwd)
	prompt := c.request(t, "session/prompt", promptParams(id, "hello"))
	type cursor struct {
		Replay   bool  `json:"replay"`
		Sequence int64 `json:"sequence"`
	}
	read := func(kind string, replay bool) (sessionUpdate, int64) {
		t.Helper()
		msg := c.read(t)
		event := update(t, msg, id, kind)
		var params struct {
			Meta struct {
				Deerflow cursor `json:"deerflow"`
			} `json:"_meta"`
		}
		if err := json.Unmarshal(msg.Params, &params); err != nil || params.Meta.Deerflow.Replay != replay || params.Meta.Deerflow.Sequence == 0 {
			t.Fatalf("wrong replay position %s err=%v", msg.Params, err)
		}
		return event, params.Meta.Deerflow.Sequence
	}
	before, cut := read("agent_message_chunk", false)
	syncRequest := c.request(t, "_deerflow/sync_session", map[string]any{"sessionId": id, "cwd": f.cwd, "replay": true})
	_, userSeq := read("user_message_chunk", true)
	replayed, replayedSeq := read("agent_message_chunk", true)
	if userSeq >= cut || replayedSeq != cut || before.Update.MessageID != replayed.Update.MessageID || chunkText(t, replayed) != "before" {
		t.Fatalf("wrong replay positions %d,%d; want %d", userSeq, replayedSeq, cut)
	}
	var result struct {
		Meta struct {
			Deerflow struct {
				Through int64 `json:"replayThrough"`
			} `json:"deerflow"`
		} `json:"_meta"`
	}
	if err := json.Unmarshal(c.success(t, syncRequest), &result); err != nil || result.Meta.Deerflow.Through != cut {
		t.Fatalf("snapshot cut %+v err=%v", result, err)
	}
	close(rest)
	after, newSeq := read("agent_message_chunk", false)
	if newSeq <= cut || after.Update.MessageID != before.Update.MessageID || chunkText(t, after) != "after" {
		t.Fatalf("live stream lost its position or message identity: %+v seq=%d cut=%d", after, newSeq, cut)
	}
	stopReason(t, c.success(t, prompt), "end_turn")
}
