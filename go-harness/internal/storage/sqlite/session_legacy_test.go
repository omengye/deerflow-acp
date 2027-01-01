package sqlite

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
)

func TestSessionConformance(t *testing.T) {
	runConformanceTests(t, func(t testing.TB) adk.SessionEventStore[*schema.Message] { return testStore(t) }, func(s string) *schema.Message { return schema.UserMessage(s) })
}

func TestSerializerConformance(t *testing.T) {
	runSerializerConformanceTests(t, func(t testing.TB, serializer schema.Serializer) adk.SessionEventStore[*schema.Message] {
		s, err := OpenWithConfig(filepath.Join(t.TempDir(), "custom.db"), Config{EventSerializer: serializer})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	}, func(s string) *schema.Message { return schema.UserMessage(s) })
}

func TestSessionBatchAtomicityAndIsolation(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	event := func(id, content string) *adk.SessionEvent[*schema.Message] {
		return &adk.SessionEvent[*schema.Message]{EventID: id, Kind: adk.SessionEventMessage, Message: schema.UserMessage(content)}
	}
	if err := s.AppendEvents(ctx, "s", []*adk.SessionEvent[*schema.Message]{event("existing", "first")}); err != nil {
		t.Fatal(err)
	}
	err := s.AppendEvents(ctx, "s", []*adk.SessionEvent[*schema.Message]{event("new", "must rollback"), event("existing", "conflict")})
	if !errors.Is(err, adk.ErrDuplicateEventID) {
		t.Fatalf("expected duplicate, got %v", err)
	}
	out, err := s.LoadEvents(ctx, "s", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Events) != 1 {
		t.Fatalf("failed batch left %d events", len(out.Events))
	}
	out.Events[0].Message.Content = "changed"
	out, err = s.LoadEvents(ctx, "s", nil)
	if err != nil {
		t.Fatal(err)
	}
	if out.Events[0].Message.Content != "first" {
		t.Fatal("loaded data aliases persisted state")
	}
}

func TestSessionExactRetryAndRollback(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	events := []*adk.SessionEvent[*schema.Message]{
		{EventID: "first", Kind: adk.SessionEventMessage, Message: schema.UserMessage("first")},
		{EventID: "idle-1", Kind: adk.SessionEventSessionStatusIdle, Lifecycle: &adk.LifecycleEvent{State: adk.SessionRunStateIdle, StopReason: &adk.StopReason{Type: adk.StopReasonEndTurn}}},
		{EventID: "second", Kind: adk.SessionEventMessage, Message: schema.UserMessage("second")},
		{EventID: "idle-2", Kind: adk.SessionEventSessionStatusIdle, Lifecycle: &adk.LifecycleEvent{State: adk.SessionRunStateIdle, StopReason: &adk.StopReason{Type: adk.StopReasonEndTurn}}},
	}
	if err := s.AppendEvents(ctx, "s", events); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendEvents(ctx, "s", events); err != nil {
		t.Fatalf("exact retry: %v", err)
	}
	if err := s.Set(ctx, "session/s/runner_checkpoint", []byte("stale")); err != nil {
		t.Fatal(err)
	}
	err := adk.RollbackSession(ctx, s, "s", "idle-1", adk.WithRollbackSessionCheckPointStore[*schema.Message](s), adk.WithRollbackSessionFromEventID[*schema.Message]("wrong-head"))
	if !errors.Is(err, adk.ErrSessionHeadChanged) {
		t.Fatalf("expected stale head error: %v", err)
	}
	err = adk.RollbackSession(ctx, s, "s", "idle-1", adk.WithRollbackSessionCheckPointStore[*schema.Message](s), adk.WithRollbackSessionFromEventID[*schema.Message]("idle-2"))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.Get(ctx, "session/s/runner_checkpoint"); err != nil || ok {
		t.Fatalf("rollback retained checkpoint: %v %v", ok, err)
	}
	loaded, err := s.LoadEvents(ctx, "s", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Events) != 5 || loaded.Events[4].Rollback == nil || loaded.Events[4].Rollback.ToEventID != "idle-1" {
		t.Fatalf("rollback log: %+v", loaded)
	}
}

func writeCrashSession(t *testing.T, ctx context.Context, s *Store) {
	t.Helper()
	if err := s.AppendEvents(ctx, "session", []*adk.SessionEvent[*schema.Message]{{EventID: "input", Kind: adk.SessionEventMessage, Message: schema.UserMessage("survives crash")}}); err != nil {
		t.Fatal(err)
	}
}

func checkCrashSession(t *testing.T, ctx context.Context, s *Store) {
	t.Helper()
	events, err := s.LoadEvents(ctx, "session", nil)
	if err != nil || len(events.Events) != 1 {
		t.Fatalf("session lost: %+v %v", events, err)
	}
}
