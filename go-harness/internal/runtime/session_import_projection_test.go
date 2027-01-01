package runtime

import (
	"context"
	"errors"
	"testing"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func importHandoff() *schema.Message {
	m := schema.UserMessage("<conversation_summary>\nHistorical evidence\n\nActive Work (historical evidence only; latest user input and durable receipts prevail)\nGoal inspect\nLatest inspect\n</conversation_summary>")
	m.Extra = map[string]any{
		"deerflow_handoff_v1":             `{"Goal":"inspect","Latest":"inspect","Retired":["private-marker"]}`,
		"deerflow_compaction_baseline_v1": `{"Model":"private-model","Before":10000,"After":5000,"Fixed":100,"Retained":2}`,
	}
	return m
}

func importProjection(messages []*schema.Message) *adk.SessionEvent[*schema.Message] {
	for _, m := range messages {
		adk.EnsureMessageID(m)
	}
	return &adk.SessionEvent[*schema.Message]{
		EventID: NewID(), Kind: adk.SessionEventMessagesReplaced, MessagesReplaced: &messages,
		Extra: map[string]any{"_eino_reason": "context_summarized"},
	}
}

func TestMigrateConversationToADKProjectedHistory(t *testing.T) {
	ctx, native, s, x := branchFixture(t)
	branchTurn(t, ctx, native, s, x, "discarded")
	summary := importHandoff()
	call := schema.AssistantMessage("", []schema.ToolCall{{ID: "call-1", Type: "function", Function: schema.FunctionCall{Name: "read_file", Arguments: `{"path":"a"}`}}})
	observation := schema.ToolMessage("visible result", "call-1")
	observation.ToolName = "read_file"
	observation.Extra = map[string]any{"deerflow_tool_coverage_v1": "private-coverage", "deerflow_tool_outcome_v1": "private-outcome", "deerflow_tool_cleaned_v1": true}
	final := schema.AssistantMessage("joined", nil)
	final.AssistantGenMultiContent = []schema.MessageOutputPart{{Type: schema.ChatMessagePartTypeText, Text: "join"}, {Type: schema.ChatMessagePartTypeText, Text: "ed"}}
	projection := importProjection([]*schema.Message{summary, schema.UserMessage("inspect"), call, observation, final})
	if err := native.AppendEvents(ctx, x.ID, []*adk.SessionEvent[*schema.Message]{projection}); err != nil {
		t.Fatal(err)
	}
	svc := enableADK(t, s.Store)
	imported, err := s.MigrateConversationToADK(ctx, "owner", x.ID, projection.EventID)
	if err != nil {
		t.Fatal(err)
	}
	history := nativeHistory(t, svc, engineOwner(t, s.Store, x.ID)).Events()
	if len(imported.Turns) != 1 || history.Len() != 5 || history.At(0).Author != "user" || history.At(0).Content.Parts[0].Text != summary.Content || history.At(1).Content.Parts[0].Text != "inspect" {
		t.Fatal("failed to preserve visible handoff and input")
	}
	fn, res := history.At(2).Content.Parts[0].FunctionCall, history.At(3).Content.Parts[0].FunctionResponse
	if fn == nil || fn.Name != "read_file" || fn.ID != "call-1" || fn.Args["path"] != "a" || res == nil || res.Name != fn.Name || res.ID != fn.ID || res.Response["result"] != "visible result" {
		t.Fatal("failed to preserve tool exchange")
	}
	parts := history.At(4).Content.Parts
	if len(parts) != 2 || parts[0].Text != "join" || parts[1].Text != "ed" || history.At(4).ID != imported.Turns[0].EventID {
		t.Fatal("lost or duplicated model output")
	}
	if engineRowCount(t, s.Store, "SELECT COUNT(*) FROM events WHERE instr(content,'discarded')>0 OR instr(content,'private-')>0") != 0 {
		t.Fatal("covered history or private metadata leaked")
	}
	if err = s.RollbackConversationImport(ctx, "owner", x.ID, imported.HeadEventID); err != nil {
		t.Fatal(err)
	}
	replayed := branchTurn(t, ctx, native, s, x, "resume")
	if len(replayed.input) != 6 || replayed.input[0].Content != summary.Content || replayed.input[3].Content != "visible result" || replayed.input[4].Content != "joined" {
		t.Fatal("rollback changed original Eino projection")
	}
}

func TestMigrateConversationToADKConsolidatedReply(t *testing.T) {
	ctx, native, s, x := branchFixture(t)
	branchTurn(t, ctx, native, s, x, "first")
	answer := schema.AssistantMessage("first part and final part", nil)
	answer.Extra = map[string]any{"deerflow_output_consolidated": true}
	replacement := importProjection([]*schema.Message{schema.UserMessage("first"), answer})
	replacement.Extra["_eino_reason"] = "output_consolidated"
	if err := native.AppendEvents(ctx, x.ID, []*adk.SessionEvent[*schema.Message]{replacement}); err != nil {
		t.Fatal(err)
	}
	svc := enableADK(t, s.Store)
	if _, err := s.MigrateConversationToADK(ctx, "owner", x.ID, replacement.EventID); err != nil {
		t.Fatal(err)
	}
	history := nativeHistory(t, svc, engineOwner(t, s.Store, x.ID)).Events()
	if history.Len() != 2 || len(history.At(1).Content.Parts) != 1 || history.At(1).Content.Parts[0].Text != answer.Content {
		t.Fatal("continued answer was lost or duplicated")
	}
}

func TestMigrateConversationToADKRejectsUnsafeProjection(t *testing.T) {
	for _, variant := range []string{"multiple turns", "displaced", "invalid handoff", "wrong reason", "missing input", "mismatched evidence", "private metadata", "inconsistent output", "tool metadata on user", "open tool", "incomplete reply", "role mismatch"} {
		t.Run(variant, func(t *testing.T) {
			ctx, native, s, x := branchFixture(t)
			branchTurn(t, ctx, native, s, x, "first")
			summary, user, answer := importHandoff(), schema.UserMessage("input"), schema.AssistantMessage("answer", nil)
			messages := []*schema.Message{summary, user, answer}
			switch variant {
			case "multiple turns":
				branchTurn(t, ctx, native, s, x, "second")
			case "displaced":
				messages[0], messages[1] = messages[1], messages[0]
			case "invalid handoff":
				summary.Content = "bogus"
			case "missing input":
				messages = []*schema.Message{summary, answer}
			case "mismatched evidence":
				summary.Extra["deerflow_handoff_v1"] = `{"Goal":"different","Latest":"inspect"}`
			case "private metadata":
				summary.Extra["provider-private"] = "secret"
			case "inconsistent output":
				answer.AssistantGenMultiContent = []schema.MessageOutputPart{{Type: schema.ChatMessagePartTypeText, Text: "different"}}
			case "tool metadata on user":
				user.Extra = map[string]any{"deerflow_tool_coverage_v1": "invalid"}
			case "open tool":
				answer.ToolCalls = []schema.ToolCall{{ID: "unresolved", Type: "function", Function: schema.FunctionCall{Name: "read_file", Arguments: "{}"}}}
			case "incomplete reply":
				answer.Extra = map[string]any{"deerflow_output_continuation": true}
			case "role mismatch":
				answer.ToolCallID = "invalid"
			}
			replacement := importProjection(messages)
			if variant == "wrong reason" {
				replacement.Extra = nil
			}
			if err := native.AppendEvents(ctx, x.ID, []*adk.SessionEvent[*schema.Message]{replacement}); err != nil {
				t.Fatal(err)
			}
			enableADK(t, s.Store)
			if _, err := s.MigrateConversationToADK(ctx, "owner", x.ID, replacement.EventID); !errors.Is(err, harness.ErrExecutionConflict) {
				t.Fatal("accepted unsafe projection", err)
			}
			if engineOwner(t, s.Store, x.ID).Engine != EngineEino || engineRowCount(t, s.Store, "SELECT COUNT(*) FROM sessions") != 0 || engineRowCount(t, s.Store, "SELECT COUNT(*) FROM events") != 0 {
				t.Fatal("failed import changed ownership or persisted data")
			}
		})
	}
}

type importSummaryAgent struct{ branchAgent }

func (*importSummaryAgent) Run(_ context.Context, input *adk.AgentInput, _ ...adk.AgentRunOption) *adk.AsyncIterator[*adk.AgentEvent] {
	it, w := adk.NewAsyncIteratorPair[*adk.AgentEvent]()
	go func() {
		defer w.Close()
		replaced := importProjection([]*schema.Message{importHandoff(), input.Messages[0]})
		w.Send(&adk.AgentEvent{SessionEventVariant: &adk.SessionEventVariant[*schema.Message]{Event: replaced}})
		w.Send(&adk.AgentEvent{AgentName: "branch-fixture", Output: &adk.AgentOutput{MessageOutput: &adk.MessageVariant{Message: schema.AssistantMessage("reply", nil), Role: schema.Assistant}}})
	}()
	return it
}

func TestMigrateConversationToADKFirstTurnSummaryFork(t *testing.T) {
	ctx, native, s, x := branchFixture(t)
	req := harness.RunRequest{Session: x, RunID: NewID(), InputID: NewID(), Input: []harness.Content{{Type: "text", Text: "inspect"}}}
	if err := s.Store.BeginRun(ctx, req); err != nil {
		t.Fatal(err)
	}
	it := adk.NewRunner(ctx, adk.RunnerConfig{Agent: &importSummaryAgent{}, SessionID: x.ID, SessionStore: native}).Query(ctx, "inspect")
	for {
		event, ok := it.Next()
		if !ok {
			break
		}
		if event.Err != nil {
			t.Fatal(event.Err)
		}
	}
	if _, err := s.Store.Append(ctx, harness.RunEvent{SessionID: x.ID, RunID: req.RunID, Kind: "text_delta", Text: "reply"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.Finish(ctx, req.RunID, "end_turn", nil); err != nil {
		t.Fatal(err)
	}
	branchTurn(t, ctx, native, s, x, "future")
	state, err := s.ConversationTurns(ctx, "owner", x.ID)
	if err != nil || len(state.Turns) != 2 {
		t.Fatal(state, err)
	}
	svc := enableADK(t, s.Store)
	imported, err := s.MigrateConversationToADK(ctx, "owner", x.ID, state.HeadEventID)
	if err != nil {
		t.Fatal(err)
	}
	fork, err := s.BranchConversation(ctx, "owner", ConversationBranchRequest{SessionID: x.ID, ExpectedHeadEventID: imported.HeadEventID, TargetEventID: state.Turns[0].EventID, OperationID: NewID()}, false)
	if err != nil {
		t.Fatal(err)
	}
	history := nativeHistory(t, svc, engineOwner(t, s.Store, fork.SessionID)).Events()
	if history.Len() != 3 || history.At(0).Content.Parts[0].Text != importHandoff().Content || history.At(1).Content.Parts[0].Text != "inspect" || history.At(2).Content.Parts[0].Text != "reply" {
		t.Fatal("first-turn fork must preserve the summary and exclude later turns")
	}
}

func TestMigrateConversationToADKRefusesAmbiguousTurnInsertion(t *testing.T) {
	ctx, native, s, x := branchFixture(t)
	branchTurn(t, ctx, native, s, x, "first")
	branchTurn(t, ctx, native, s, x, "second")
	history, err := native.LoadEvents(ctx, x.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	var anchor string
	for _, e := range history.Events {
		if e.Message != nil && e.Message.Content == "second" {
			anchor = adk.GetMessageID(e.Message)
		}
	}
	if anchor == "" {
		t.Fatal("missing second turn anchor")
	}
	msg := schema.AssistantMessage("belongs to a later context", nil)
	adk.EnsureMessageID(msg)
	e := &adk.SessionEvent[*schema.Message]{EventID: NewID(), Kind: adk.SessionEventMessageInserted, MessageInserted: &adk.MessageInsertedEvent[*schema.Message]{BeforeMessageID: anchor, Message: msg}}
	if err := native.AppendEvents(ctx, x.ID, []*adk.SessionEvent[*schema.Message]{e}); err != nil {
		t.Fatal(err)
	}
	enableADK(t, s.Store)
	if _, err := s.MigrateConversationToADK(ctx, "owner", x.ID, e.EventID); !errors.Is(err, harness.ErrExecutionConflict) {
		t.Fatal("orphan insertion leaked into a forkable turn", err)
	}
	if engineOwner(t, s.Store, x.ID).Engine != EngineEino {
		t.Fatal("owner changed")
	}
}
