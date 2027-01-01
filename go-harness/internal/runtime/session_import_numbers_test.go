package runtime

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

func TestMigrateConversationToADKNumberRoundTrip(t *testing.T) {
	for _, raw := range []string{`{"order_id":9007199254740993}`, `{"a":[{"id":9.007199254740993e15}]}`, `{"nested":[1e-1000000000]}`, `{"x":{"id":1,"\u0069d":2}}`} {
		ctx, native, s, x := branchFixture(t)
		branchTurn(t, ctx, native, s, x, "inspect")
		call := schema.AssistantMessage("", []schema.ToolCall{{ID: "id", Type: "function", Function: schema.FunctionCall{Name: "mcp_lookup", Arguments: raw}}})
		projection := importProjection([]*schema.Message{schema.UserMessage("inspect"), call, schema.ToolMessage("result", "id"), schema.AssistantMessage("answer", nil)})
		if err := native.AppendEvents(ctx, x.ID, []*adk.SessionEvent[*schema.Message]{projection}); err != nil {
			t.Fatal(err)
		}
		enableADK(t, s.Store)
		if _, err := s.MigrateConversationToADK(ctx, "owner", x.ID, projection.EventID); !errors.Is(err, harness.ErrExecutionConflict) {
			t.Fatal("migration accepted ambiguous tool arguments", raw, err)
		}
		if engineOwner(t, s.Store, x.ID).Engine != EngineEino || engineRowCount(t, s.Store, "SELECT COUNT(*) FROM sessions") != 0 {
			t.Fatal("rejected import changed ownership")
		}
	}
}

func TestADKHistoryNumberRoundTrip(t *testing.T) {
	ctx := t.Context()
	store, _ := newSessionTestStore(t)
	svc := enableADK(t, store)
	host := NewService(store, nil, "test")
	x, err := host.NewSession(ctx, "owner", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b := engineOwner(t, store, x.ID)
	s := nativeHistory(t, svc, b)
	run := engineRun(t, store, x)
	input := nativeText(ctx, run, "user", "user", "inspect")
	call := nativeText(ctx, run, "lead", "model", "")
	call.Content.Parts = []*genai.Part{{FunctionCall: &genai.FunctionCall{ID: "id", Name: "mcp_lookup", Args: map[string]any{"order_id": 42}}}}
	answer := nativeText(ctx, run, "lead", "model", "answer")
	response := nativeText(ctx, run, "lead", "user", "")
	response.Content.Parts = []*genai.Part{{FunctionResponse: &genai.FunctionResponse{ID: "id", Name: "mcp_lookup", Response: map[string]any{"result": "ok"}}}}
	for i, event := range []*session.Event{input, call, response, answer} {
		event.Timestamp = input.Timestamp.Add(time.Duration(i) * time.Millisecond)
		if err = svc.AppendEvent(ctx, s, event); err != nil {
			t.Fatal(err)
		}
	}
	if err = store.Finish(ctx, run, "end_turn", nil); err != nil {
		t.Fatal(err)
	}
	state, err := host.ConversationTurns(ctx, "owner", x.ID)
	if err != nil || len(state.Turns) != 1 {
		t.Fatal(state, err)
	}
	get := func() error {
		_, err := svc.Get(ctx, &session.GetRequest{AppName: b.AppName, UserID: b.UserID, SessionID: b.NativeSessionID})
		return err
	}
	// Simulate an older release that stored unvalidated JSON. Read it
	// through the official database service as well as the branch path.
	for _, n := range []string{"9.007199254740993e15", "1e-99999999", "9007199254740993"} {
		call.Content.Parts[0].FunctionCall.Args["order_id"] = []any{map[string]any{"nested": json.Number(n)}}
		raw, err := json.Marshal(call.Content)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = store.db.Exec("UPDATE events SET content=? WHERE id=? AND session_id=?", string(raw), call.ID, b.NativeSessionID); err != nil {
			t.Fatal(err)
		}
		if err = get(); !errors.Is(err, harness.ErrExecutionConflict) {
			t.Fatal("read rounded tool arguments", n, err)
		}
		for _, rewind := range []bool{false, true} {
			req := ConversationBranchRequest{SessionID: x.ID, ExpectedHeadEventID: state.HeadEventID, TargetEventID: state.Turns[0].EventID, OperationID: NewID()}
			if _, err = host.BranchConversation(ctx, "owner", req, rewind); !errors.Is(err, harness.ErrExecutionConflict) {
				t.Fatal("copied rounded arguments", n, err)
			}
			if engineOwner(t, store, x.ID) != b || engineRowCount(t, store, "SELECT COUNT(*) FROM sessions") != 1 {
				t.Fatal("failed branch changed owner")
			}
		}
	}
}
