package eino

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	durablebudget "github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
)

func TestBatchOnlyAgentDispatchesAndMatchesStreamEvents(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", streaming), func(t *testing.T) {
			ctx := t.Context()
			store, err := sqlite.Open(filepath.Join(t.TempDir(), "timeline.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			adapter := &recordingTool{}
			fake := toolScript()
			agent, err := adk.NewChatModelAgent(ctx, &adk.ChatModelAgentConfig{
				Name: "dynamic", Model: fake, MaxIterations: 3,
				ToolsConfig: adk.ToolsConfig{ToolsNodeConfig: compose.ToolsNodeConfig{
					BatchTools: func(ctx context.Context, _ *schema.Message, calls []schema.ToolCall) (context.Context, []tool.BaseTool, error) {
						if len(calls) != 1 || calls[0].Function.Name != "read_workspace" {
							return ctx, nil, fmt.Errorf("unexpected tools: %v", calls)
						}
						return ctx, []tool.BaseTool{adapter}, nil
					},
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			r := adk.NewRunner(ctx, adk.RunnerConfig{Agent: agent, EnableStreaming: streaming, SessionID: "session", SessionStore: store})
			iter := r.Query(ctx, "read", adk.WithTimelineEvents())
			refs := map[string]*schema.Message{}
			ends := map[string]*schema.Message{}
			for {
				e, ok := iter.Next()
				if !ok {
					break
				}
				if e.Err != nil {
					t.Fatal(e.Err)
				}
				v := e.SessionEventVariant
				if v != nil && v.Event != nil && v.Event.Message != nil {
					id := v.Event.EventID
					if ends[id] != nil {
						t.Fatalf("duplicate final event %q", id)
					}
					ends[id] = v.Event.Message
				}
				if e.Output == nil || e.Output.MessageOutput == nil || !e.Output.MessageOutput.IsStreaming {
					continue
				}
				msg, err := schema.ConcatMessageStream(e.Output.MessageOutput.MessageStream)
				if err != nil {
					t.Fatal(err)
				}
				if v == nil || v.MessageStreamRef == nil || v.MessageStreamRef.EventID == "" {
					t.Fatal("missing stream identity")
				}
				id := v.MessageStreamRef.EventID
				if refs[id] != nil {
					t.Fatalf("duplicate stream %q", id)
				}
				refs[id] = msg
			}
			if fake.calls != 2 || adapter.calls.Load() != 1 {
				t.Fatalf("dynamic-only graph: model=%d tool=%d", fake.calls, adapter.calls.Load())
			}
			if streaming && len(refs) == 0 {
				t.Fatal("no live message references")
			}
			got, err := store.LoadEvents(ctx, "session", nil)
			if err != nil {
				t.Fatal(err)
			}
			persisted := map[string]*schema.Message{}
			var replies int
			for _, ev := range got.Events {
				if ev.Message == nil {
					continue
				}
				persisted[ev.EventID] = ev.Message
				if ev.Message.Role == schema.Assistant && ev.Message.Content == "done" {
					replies++
				}
			}
			if replies != 1 {
				t.Fatalf("final replies persisted=%d", replies)
			}
			for id, msg := range refs {
				for _, final := range []*schema.Message{ends[id], persisted[id]} {
					if final == nil || final.Role != msg.Role || final.Content != msg.Content || final.ToolCallID != msg.ToolCallID || len(final.ToolCalls) != len(msg.ToolCalls) {
						t.Fatalf("stream %q differs from live end or durable message: live=%+v final=%+v", id, msg, final)
					}
				}
			}
		})
	}
}

func TestSessionBusyRejectsSecondInputBeforeDispatch(t *testing.T) {
	ctx := t.Context()
	started, release := make(chan struct{}), make(chan struct{})
	model := &scriptedModel{stream: func(ctx context.Context, i int, _ []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
		if i == 0 {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return textStream("done"), nil
	}}
	e := newTestEngine(t, Config{ChatModel: model})
	done := make(chan error, 1)
	go func() { _, err := e.Run(ctx, request("first"), nil, nil); done <- err }()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("first run exited before dispatch: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("first model call did not start")
	}
	second, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, err := e.Run(second, request("second"), nil, nil)
	close(release)
	select {
	case firstErr := <-done:
		if firstErr != nil {
			t.Fatal(firstErr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("first run did not release its session")
	}
	if !errors.Is(err, harness.ErrBusy) || !errors.Is(err, adk.ErrSessionBusy) || model.calls != 1 {
		t.Fatalf("concurrent input: calls=%d err=%v", model.calls, err)
	}
	if _, err = e.Run(ctx, request("second"), nil, nil); err != nil || model.calls != 2 {
		t.Fatalf("retry after release: calls=%d err=%v", model.calls, err)
	}
}

func TestResumeRunningWriteFailurePreservesPendingApprovals(t *testing.T) {
	f := newParallelPermissionFixture(t, "running-failure")
	f.approveAll(t)
	ctx := WithExecutionHooks(durablebudget.WithScope(t.Context(), f.scope), f.hooks)
	key := f.staged.ID
	before := bytes.Clone(f.staged.Data)
	// Let Eino commit its intent, then fail the actual admission write.
	if _, err := f.store.DB().ExecContext(ctx, `CREATE TRIGGER fail_running BEFORE INSERT ON eino_session_events
  WHEN NEW.kind='session.status_running' BEGIN SELECT RAISE(ABORT,'injected admission failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.engine.Resume(ctx, f.req, key, f.emit, nil); err == nil {
		t.Fatal("failed admission reported success")
	}
	last, err := f.store.LoadEvents(ctx, f.req.Session.ID, &adk.LoadSessionEventsRequest{Reverse: true, Limit: 1})
	if err != nil || len(last.Events) != 1 || last.Events[0].Kind != "x.resume.request_started" {
		t.Fatalf("missing resume intent: %+v %v", last, err)
	}
	if f.staged.Remove || !bytes.Equal(before, f.staged.Data) || f.tool.calls.Load() != 0 || f.model.calls != 1 {
		t.Fatalf("admission failure consumed state: deleted=%t tool=%d model=%d", f.staged.Remove, f.tool.calls.Load(), f.model.calls)
	}
	if _, err = f.store.DB().ExecContext(ctx, "DROP TRIGGER fail_running"); err != nil {
		t.Fatal(err)
	}
	f.assertCompleted(t, key)
}

func TestSessionReplayPageLimitRejectsPartialContext(t *testing.T) {
	ctx := t.Context()
	s, err := sqlite.Open(filepath.Join(t.TempDir(), "pages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var batch []*adk.SessionEvent[*schema.Message]
	for i := 0; i < 101; i++ {
		batch = append(batch, &adk.SessionEvent[*schema.Message]{EventID: fmt.Sprintf("msg-%d", i), Kind: adk.SessionEventMessage, Message: schema.UserMessage("history")})
	}
	if err = s.AppendEvents(ctx, "long", batch); err != nil {
		t.Fatal(err)
	}
	fake := toolScript()
	a, err := adk.NewChatModelAgent(ctx, &adk.ChatModelAgentConfig{Name: "long", Model: fake})
	if err != nil {
		t.Fatal(err)
	}
	r := adk.NewRunner(ctx, adk.RunnerConfig{Agent: a, SessionID: "long", SessionStore: s, SessionConfig: &adk.SessionConfig[*schema.Message]{MaxReplayLoadPages: 1}})
	events := r.Query(ctx, "new input")
	var runErr error
	for {
		e, ok := events.Next()
		if !ok {
			break
		}
		runErr = errors.Join(runErr, e.Err)
	}
	if !errors.Is(runErr, adk.ErrSessionScanLimitExceeded) || fake.calls != 0 {
		t.Fatalf("incomplete replay: model=%d err=%v", fake.calls, runErr)
	}
}
