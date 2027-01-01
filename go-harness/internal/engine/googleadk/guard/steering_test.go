package guard

import (
	"context"
	"errors"
	"iter"
	"path/filepath"
	"slices"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/continuation"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/sessiondb"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/plugin"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/adk/v2/tool/toolconfirmation"
	"google.golang.org/genai"
)

type steeringScript struct {
	delivered []int
	pending   bool
	race      bool
	doneOnly  bool
}

type steeringStore struct {
	session.Service
	fault error
}

func (s *steeringStore) AppendEvent(ctx context.Context, native session.Session, e *session.Event) error {
	if s.fault != nil && e.Author == "user" && len(e.Actions.StateDelta) > 0 {
		return s.fault
	}
	return s.Service.AppendEvent(ctx, native, e)
}

func TestSteeringRetryAfterPersistenceFault(t *testing.T) {
	for _, step := range []string{"append", "acknowledge"} {
		t.Run(step, func(t *testing.T) {
			fault := errors.New("simulated write failure")
			store := &steeringStore{Service: session.InMemoryService()}
			if step == "append" {
				store.fault = fault
			}
			acks := 0
			feed := interaction.SteeringFeed{
				Read: func(context.Context, int64) ([]harness.SteeringRecord, error) {
					return []harness.SteeringRecord{{Sequence: 7, Text: "abort write", Status: "accepted", SessionID: "session", RunID: "run"}}, nil
				},
				Applied: func(_ context.Context, seq []int64) error {
					acks++
					if !slices.Equal(seq, []int64{7}) {
						return harness.ErrExecutionConflict
					}
					if step == "acknowledge" && acks == 1 {
						return fault
					}
					return nil
				},
			}
			ctx := interaction.WithSteering(t.Context(), feed)
			run := func() error {
				cfg := testConfig()
				cfg.Sessions = store
				g, err := New(cfg)
				if err != nil {
					t.Fatal(err)
				}
				m := &steeringScript{doneOnly: true}
				a, err := llmagent.New(llmagent.Config{Name: "worker", Model: m})
				if err != nil {
					t.Fatal(err)
				}
				rc := runner.Config{AppName: "app", Agent: a, SessionService: store, AutoCreateSession: true}
				rc.PluginConfig.Plugins = []*plugin.Plugin{g.Plugin()}
				r, err := runner.New(rc)
				if err != nil {
					t.Fatal(err)
				}
				var runErr error
				for _, err := range r.Run(ctx, "user", "session", genai.NewContentFromText("start", genai.RoleUser), agent.RunConfig{}) {
					if err != nil {
						runErr = err
						break
					}
				}
				if g.Err() != nil {
					if len(m.delivered) != 0 {
						t.Fatal("called model before durable steering")
					}
				} else if !slices.Equal(m.delivered, []int{1}) {
					t.Fatalf("retry has missing or duplicate history: %v", m.delivered)
				}
				return errors.Join(g.Err(), runErr)
			}
			if err := run(); !errors.Is(err, fault) {
				t.Fatalf("lost persistence failure: %v", err)
			}
			if step == "append" && acks != 0 {
				t.Fatal("acknowledged an unpersisted event")
			}
			store.fault = nil
			if err := run(); err != nil {
				t.Fatal(err)
			}
			if acks != 1 && step == "append" || acks != 2 && step == "acknowledge" {
				t.Fatalf("unexpected acknowledgements: %d", acks)
			}
		})
	}
}

func (*steeringScript) Name() string                     { return "steering" }
func (*steeringScript) Capabilities() model.Capabilities { return model.Capabilities{} }
func (m *steeringScript) GenerateContent(_ context.Context, r *model.LLMRequest, _ bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		count := 0
		for _, c := range r.Contents {
			for _, p := range c.Parts {
				if p.Text == "abort write" {
					count++
				}
			}
		}
		m.delivered = append(m.delivered, count)
		content := genai.NewContentFromText("done", genai.RoleModel)
		if !m.doneOnly && len(m.delivered) == 1 {
			m.pending = !m.race
			content = genai.NewContentFromFunctionCall("write", map[string]any{}, genai.RoleModel)
			content.Parts[0].FunctionCall.ID = "call"
		}
		yield(&model.LLMResponse{Content: content}, nil)
	}
}

func TestSteeringStopsEffectAndPersistsExactlyOnce(t *testing.T) {
	for _, phase := range []string{"before_approval", "after_approval", "during_transaction"} {
		t.Run(phase, func(t *testing.T) {
			db, err := sqlite.Open(filepath.Join(t.TempDir(), "session.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			service, err := sessiondb.New(db.DB())
			if err != nil {
				t.Fatal(err)
			}
			if _, err = service.Create(t.Context(), &session.CreateRequest{AppName: "app", UserID: "user", SessionID: "session"}); err != nil {
				t.Fatal(err)
			}
			m := &steeringScript{race: phase != "before_approval"}
			var applied []int64
			feed := interaction.SteeringFeed{
				Read: func(_ context.Context, cursor int64) ([]harness.SteeringRecord, error) {
					if cursor >= 5 || (!m.pending && len(applied) == 0) {
						return nil, nil
					}
					status := "accepted"
					if len(applied) > 0 {
						status = "applied"
					}
					return []harness.SteeringRecord{{Sequence: 5, Text: "abort write", Status: status, SessionID: "session", RunID: "run"}}, nil
				},
				Pending: func(context.Context) (bool, error) { return m.pending, nil },
				Applied: func(_ context.Context, seq []int64) error {
					applied = append(applied, seq...)
					m.pending = false
					return nil
				},
			}
			writes, approvals := 0, 0
			fn, err := functiontool.New(functiontool.Config{Name: "write"}, func(agent.Context, struct{}) (map[string]string, error) {
				writes++
				return map[string]string{"status": "done"}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			a, err := llmagent.New(llmagent.Config{Name: "worker", Model: m, Tools: []tool.Tool{fn}})
			if err != nil {
				t.Fatal(err)
			}
			cfg := testConfig()
			cfg.Sessions = service
			if phase == "after_approval" {
				cfg.Receipts = receipts{{SessionID: "session", RunID: "run", ToolCallID: "call", ToolName: "write", State: harness.ReceiptPending, ArgumentsDigest: digest([]byte("{}"))}}
			}
			var events []string
			cfg.Authorize = func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
				approvals++
				if phase == "after_approval" && approvals == 1 {
					return "", tool.ErrConfirmationRequired
				}
				return harness.AllowOnce, nil
			}
			cfg.Emit = func(ctx context.Context, e harness.RunEvent) error {
				events = append(events, e.Kind)
				if e.Kind == "tool_execute" {
					if !interaction.SteeringFenced(ctx) {
						return errors.New("missing dispatch fence")
					}
					m.pending = true
					return interaction.ErrSteered
				}
				if e.Kind == "tool_end" && (e.Receipt == nil || e.Receipt.FailureCode != "steered" || e.Receipt.State != harness.ReceiptNotExecuted) {
					return errors.New("missing non-execution receipt")
				}
				return nil
			}
			// Start a fresh Guard and Runner to force the retry to read ADK's durable
			// history, including the cursor carried by the steering event itself.
			attempts := 2
			if phase == "after_approval" {
				attempts++
			}
			var invocation, confirmation string
			for i := range attempts {
				g, err := New(cfg)
				if err != nil {
					t.Fatal(err)
				}
				rc := runner.Config{AppName: "app", Agent: a, SessionService: service}
				rc.PluginConfig.Plugins = []*plugin.Plugin{g.Plugin()}
				r, err := continuation.New(rc)
				if err != nil {
					t.Fatal(err)
				}
				ctx := interaction.WithSteering(t.Context(), feed)
				var stream iter.Seq2[*session.Event, error]
				if phase == "after_approval" && i == 1 {
					if confirmation == "" || invocation == "" {
						t.Fatal("missing approval checkpoint")
					}
					m.pending = true
					reply := genai.NewContentFromFunctionResponse(toolconfirmation.FunctionCallName, map[string]any{"confirmed": true}, genai.RoleUser)
					reply.Parts[0].FunctionResponse.ID = confirmation
					stream = r.Resume(ctx, "user", "session", invocation, reply, agent.RunConfig{})
				} else {
					stream = r.Run(ctx, "user", "session", genai.NewContentFromText("start", genai.RoleUser), agent.RunConfig{})
				}
				for e, err := range stream {
					if err != nil {
						t.Fatal(err)
					}
					if e != nil {
						for fn := range e.FunctionCalls() {
							if fn.Name == toolconfirmation.FunctionCallName {
								confirmation, invocation = fn.ID, e.InvocationID
							}
						}
					}
				}
				if g.Err() != nil {
					t.Fatal(g.Err())
				}
			}
			if writes != 0 || !slices.Equal(m.delivered, []int{0, 1, 1}) || !slices.Equal(applied, []int64{5}) {
				t.Fatalf("writes=%d history=%v applied=%v events=%v", writes, m.delivered, applied, events)
			}
			if phase == "during_transaction" && (approvals != 1 || !slices.Equal(events, []string{"tool_start", "tool_execute", "tool_end"})) {
				t.Fatalf("fence: %v %d", events, approvals)
			}
			if phase == "after_approval" && (approvals != 3 || !slices.Equal(events, []string{"tool_start", "tool_end"})) {
				t.Fatalf("confirmation: %v %d", events, approvals)
			}
			if !m.race && (approvals != 0 || !slices.Equal(events, []string{"tool_start", "tool_end"})) {
				t.Fatalf("preflight: %v %d", events, approvals)
			}
		})
	}
}
