package background

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"sync/atomic"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/continuation"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/sessiondb"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/adk/v2/tool/toolconfirmation"
	"google.golang.org/genai"
)

// Exercise the same SQLite transaction boundary as background worker sessions.
func fixtureAttemptEvents(t *testing.T, s *Service, ctx context.Context) (func(context.Context) error, func() int) {
	t.Helper()
	scope, ok := ScopeFromContext(ctx)
	if !ok {
		t.Fatal("missing attempt scope")
	}
	db, err := sessiondb.New(s.store.DB())
	if err != nil {
		t.Fatal(err)
	}
	id := scope.Binding.ChildSessionID
	created, err := db.Create(ctx, &session.CreateRequest{AppName: "app", UserID: "user", SessionID: id})
	if err != nil {
		t.Fatal(err)
	}
	appendEvent := func(work context.Context) error {
		tx, err := s.store.DB().BeginTx(work, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err = s.CheckEffectTx(work, tx, scope); err != nil {
			return err
		}
		writer, err := sessiondb.InTx(tx)
		if err != nil {
			return err
		}
		event := session.NewEvent(work, "invocation")
		event.Author = "user"
		event.Content = genai.NewContentFromText("hello", genai.RoleUser)
		if err = writer.AppendEvent(work, created.Session, event); err != nil {
			return err
		}
		return tx.Commit()
	}
	return appendEvent, func() int {
		read, err := db.Get(ctx, &session.GetRequest{AppName: "app", UserID: "user", SessionID: id})
		if err != nil {
			t.Fatal(err)
		}
		return read.Session.Events().Len()
	}
}

// Rebuild a real ADK agent and SQLite session service for each attempt.
// Only the saved invocation and validated confirmation may resume the probe.
type approvalModel struct {
	drainModel
	resume bool
}

func (m *approvalModel) GenerateContent(ctx context.Context, req *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	if !m.resume {
		return m.drainModel.GenerateContent(ctx, req, stream)
	}
	return func(yield func(*model.LLMResponse, error) bool) {
		if m.calls.Add(1) != 1 {
			yield(nil, errors.New("duplicate resume inference"))
			return
		}
		yield(&model.LLMResponse{Content: genai.NewContentFromText("approved", genai.RoleModel), FinishReason: genai.FinishReasonStop, TurnComplete: true}, nil)
	}
}

func fixtureApprovalRun(ctx context.Context, s *Service, scope TaskScope, target *atomic.Value, resumed *atomic.Int64) (string, error) {
	db, err := sessiondb.New(s.store.DB())
	if err != nil {
		return "", err
	}
	id := scope.Binding.ChildSessionID
	fn, err := functiontool.New(functiontool.Config{Name: "probe", RequireConfirmation: true}, func(c agent.Context, _ map[string]any) (map[string]any, error) {
		if scope.Attempt != 2 || c.ToolConfirmation() == nil || !c.ToolConfirmation().Confirmed || resumed.Add(1) != 1 {
			return nil, errors.New("unexpected dispatch")
		}
		return map[string]any{"ok": true}, nil
	})
	if err != nil {
		return "", err
	}
	a, err := llmagent.New(llmagent.Config{Name: "worker", Model: &approvalModel{resume: scope.Attempt == 2}, Tools: []tool.Tool{fn}})
	if err != nil {
		return "", err
	}
	r, err := continuation.New(runner.Config{AppName: "app", Agent: a, SessionService: db})
	if err != nil {
		return "", err
	}
	if scope.Attempt == 1 {
		if _, err = db.Create(ctx, &session.CreateRequest{AppName: "app", UserID: "user", SessionID: id}); err != nil {
			return "", err
		}
		var address, inv string
		for ev, err := range r.Run(ctx, "user", id, genai.NewContentFromText("start", genai.RoleUser), agent.RunConfig{}) {
			if err != nil {
				return "", err
			}
			for call := range ev.FunctionCalls() {
				if call.Name == toolconfirmation.FunctionCallName {
					address, inv = call.ID, ev.InvocationID
				}
			}
		}
		if address == "" || inv == "" {
			return "", errors.New("missing confirmation")
		}
		target.Store(address)
		return "", StageADKCheckpoint(ctx, []byte(inv), []string{address})
	}
	inv, ok, err := s.CheckpointsForAttempt().Get(ctx, scope.Binding.TaskID+"/checkpoint")
	if err != nil {
		return "", err
	}
	if !ok || len(inv) == 0 {
		return "", errors.New("missing invocation")
	}
	task, err := s.tasks.Get(ctx, scope.Binding.TaskID)
	if err != nil {
		return "", err
	}
	var address adkAddress
	var decisions map[string]bool
	if json.Unmarshal(task.Checkpoint, &address) != nil || len(address.Targets) != 1 ||
		json.Unmarshal(task.PendingResume, &decisions) != nil || len(decisions) != 1 || !decisions[address.Targets[0]] {
		return "", errors.New("missing durable approval")
	}
	msg := genai.NewContentFromFunctionResponse(toolconfirmation.FunctionCallName, map[string]any{"confirmed": true}, genai.RoleUser)
	msg.Parts[0].FunctionResponse.ID = address.Targets[0]
	var answer string
	for ev, err := range r.Resume(ctx, "user", id, string(inv), msg, agent.RunConfig{}) {
		if err != nil {
			return "", err
		}
		if ev.Content != nil {
			for _, p := range ev.Content.Parts {
				if p.Text == "approved" && !ev.Partial {
					answer = p.Text
				}
			}
		}
	}
	if answer == "" || resumed.Load() != 1 {
		return "", errors.New("missing approved result")
	}
	return answer, StageADKCheckpoint(ctx, nil, nil)
}
