package runtime

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
)

func TestPromptSubmissionAtomicWithAcceptedInput(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	native, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = native.Close() })
	store, err := NewStore(ctx, native.DB())
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	owner := "first"
	calls := 0
	s := NewService(store, testEngine(func(context.Context, harness.RunRequest, harness.EventHandler, harness.PermissionHandler) (harness.RunResult, error) {
		calls++
		return harness.RunResult{StopReason: "end_turn"}, nil
	}), "model")
	session, err := s.NewSession(ctx, owner, work)
	if err != nil {
		t.Fatal(err)
	}
	const key = "键 123"
	var ack string
	var duplicate bool
	submission := &PromptSubmission{Key: key, Inserted: func(ctx context.Context, runID string, exists bool, sequence int64) error {
		if !exists && sequence <= 0 {
			t.Fatal("missing durable event sequence")
		}
		found, err := s.PromptRun(ctx, owner, session.ID, key)
		if err != nil || found != runID || runID == "" {
			t.Fatalf("callback before commit: stored=%q callback=%q err=%v", found, runID, err)
		}
		ack, duplicate = runID, exists
		return nil
	}}
	prompt := []harness.Content{{Type: "text", Text: "hello"}}
	run := func() error {
		_, err := s.RunSubmitted(ctx, owner, session.ID, prompt, nil, nil, submission)
		return err
	}
	// A failed insertion rolls back the key, so the same submission can be retried.
	if _, err = native.DB().Exec(`CREATE TRIGGER reject_input BEFORE INSERT ON harness_events BEGIN SELECT RAISE(ABORT,'fixture'); END`); err != nil {
		t.Fatal(err)
	}
	if err = run(); err == nil || ack != "" || calls != 0 {
		t.Fatalf("unexpected insertion: ack=%q calls=%d err=%v", ack, calls, err)
	}
	if _, err = native.DB().Exec(`DROP TRIGGER reject_input`); err != nil {
		t.Fatal(err)
	}
	if err = run(); err != nil || ack == "" || duplicate || calls != 1 {
		t.Fatalf("first insertion: ack=%q duplicate=%t calls=%d err=%v", ack, duplicate, calls, err)
	}
	first := ack
	if err = native.Close(); err != nil {
		t.Fatal(err)
	}
	native, err = sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	store, err = NewStore(ctx, native.DB())
	if err != nil {
		t.Fatal(err)
	}
	owner = "reconnected"
	s = NewService(store, nil, "model")
	if _, err = s.Load(ctx, owner, session.ID, work, false, nil); err != nil {
		t.Fatal(err)
	}
	if _, err = s.PromptRun(ctx, "another connection", session.ID, key); !errors.Is(err, harness.ErrNotAttached) {
		t.Fatalf("cross-connection lookup: %v", err)
	}
	if err = run(); err != nil || !duplicate || ack != first {
		t.Fatalf("redelivery after restart: ack=%q duplicate=%t err=%v", ack, duplicate, err)
	}
	history, err := store.History(ctx, session.ID)
	if err != nil || len(history) != 1 || history[0].Kind != "user_message" || history[0].RunID != first {
		t.Fatalf("replay after retry: %+v %v", history, err)
	}
	// A local command uses the same insertion boundary as a model-backed
	// prompt. The key is scoped to this new session and can be used again.
	session, err = s.NewSession(ctx, owner, work)
	if err != nil {
		t.Fatal(err)
	}
	prompt[0].Text = "/goal use local tools"
	if err = run(); err != nil || duplicate || ack == first {
		t.Fatalf("local command insertion: ack=%q duplicate=%t err=%v", ack, duplicate, err)
	}
	firstGoal, err := store.Goal(ctx, session.ID)
	if err != nil || firstGoal == nil {
		t.Fatalf("missing goal: %v", err)
	}
	commandID := ack
	if err = run(); err != nil || !duplicate || ack != commandID {
		t.Fatalf("local command retry: ack=%q duplicate=%t err=%v", ack, duplicate, err)
	}
	goal, err := store.Goal(ctx, session.ID)
	if err != nil || goal == nil || goal.ID != firstGoal.ID {
		t.Fatalf("command executed twice: %+v %v", goal, err)
	}
}
