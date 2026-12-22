package sqlite

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
)

func TestSessionRejectsInvalidDirectWritesAtomically(t *testing.T) {
	type event = adk.SessionEvent[*schema.Message]
	s := testStore(t)
	empty := []*schema.Message{}
	var missing []*schema.Message
	clear := &event{EventID: "clear", Kind: adk.SessionEventMessagesReplaced, MessagesReplaced: &empty}
	for name, bad := range map[string]*event{
		"wrong kind":            {Kind: adk.SessionEventSessionError, Message: schema.UserMessage("a")},
		"two payloads":          {Kind: adk.SessionEventMessage, Message: schema.UserMessage("a"), MessagesReplaced: &empty},
		"nil replacement":       {Kind: adk.SessionEventMessagesReplaced, MessagesReplaced: &missing},
		"nil entry":             {Kind: adk.SessionEventMessagesReplaced, MessagesReplaced: &[]*schema.Message{nil}},
		"identity mismatch":     {Kind: adk.SessionEventMessageUpdated, MessageUpdated: &adk.MessageUpdatedEvent[*schema.Message]{MessageID: "a", Message: &schema.Message{Extra: map[string]any{"_eino_msg_id": "b"}}}},
		"duplicate deletion":    {Kind: adk.SessionEventMessagesDeleted, MessagesDeleted: &adk.MessagesDeletedEvent{MessageIDs: []string{"a", "a"}}},
		"empty id":              {Kind: adk.SessionEventMessagesDeleted, MessagesDeleted: &adk.MessagesDeletedEvent{MessageIDs: []string{""}}},
		"span missing start":    {Kind: adk.SessionEventSpanModelRequestStart, Span: &adk.SpanEvent{Kind: adk.SpanKindModel, Model: &adk.ModelSpanMeta{}}},
		"ambiguous span":        {Kind: adk.SessionEventSpanToolCallEnd, Span: &adk.SpanEvent{Kind: adk.SpanKindTool, EndedAt: time.Now(), Model: &adk.ModelSpanMeta{}, Tool: &adk.ToolSpanMeta{}}},
		"missing rollback head": {Kind: adk.SessionEventRollback, Rollback: &adk.SessionRollbackEvent{ToEventID: "target"}},
	} {
		t.Run(name, func(t *testing.T) {
			bad.EventID = "bad"
			if _, err := EncodeSessionEvent(bad); err == nil {
				t.Fatal("invalid direct write allowed")
			}
			if err := s.AppendEvents(t.Context(), name, []*event{clear, bad}); err == nil {
				t.Fatal("invalid batch allowed")
			}
			got, err := s.LoadEvents(t.Context(), name, nil)
			if err != nil || len(got.Events) != 0 {
				t.Fatalf("partial write: %+v %v", got, err)
			}
		})
	}
}

func TestSessionModelUsageSurvivesReopenAndExactRetry(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "usage.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if s != nil {
			s.Close()
		}
	}()
	at := time.Now().UTC()
	usage := schema.TokenUsage{PromptTokens: 25, CompletionTokens: 10, TotalTokens: 35,
		PromptTokenDetails:      schema.PromptTokenDetails{CachedTokens: 17, CacheWriteTokens: 3},
		CompletionTokensDetails: schema.CompletionTokensDetails{ReasoningTokens: 4}}
	modelEnd := func(id string, u *schema.TokenUsage) *adk.SessionEvent[*schema.Message] {
		return &adk.SessionEvent[*schema.Message]{EventID: id, TurnID: "turn", Kind: adk.SessionEventSpanModelRequestEnd,
			Span: &adk.SpanEvent{Kind: adk.SpanKindModel, SpanID: id, StartedAt: at, EndedAt: at.Add(time.Second),
				Model: &adk.ModelSpanMeta{Usage: u}}}
	}
	batch := []*adk.SessionEvent[*schema.Message]{modelEnd("known", &usage), modelEnd("unknown", nil)}
	if err = s.AppendEvents(ctx, "s", batch); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.AppendEvents(ctx, "s", batch); err != nil {
		t.Fatal(err)
	}
	got, err := s.LoadEvents(ctx, "s", nil)
	if err != nil || len(got.Events) != 2 {
		t.Fatalf("exact retry: %+v %v", got, err)
	}
	if u := got.Events[0].Span.Model.Usage; u == nil || *u != usage || got.Events[0].TurnID != "turn" || got.Events[1].Span.Model.Usage != nil {
		t.Fatalf("usage changed: %+v, %+v", u, got.Events[1].Span.Model.Usage)
	}
	if err = s.AppendEvents(ctx, "s", []*adk.SessionEvent[*schema.Message]{modelEnd("unknown", &schema.TokenUsage{})}); !errors.Is(err, adk.ErrDuplicateEventID) {
		t.Fatalf("unknown usage conflated with zero: %v", err)
	}
}
