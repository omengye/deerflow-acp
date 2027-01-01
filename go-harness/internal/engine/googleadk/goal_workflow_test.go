package googleadk

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/continuation"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/goalflow"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

type goalChatFixture struct{ inputs []string }

func (*goalChatFixture) Name() string                     { return "goal_chat" }
func (*goalChatFixture) Capabilities() model.Capabilities { return model.Capabilities{} }
func (m *goalChatFixture) GenerateContent(ctx context.Context, req *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		var desc strings.Builder
		for _, c := range req.Contents {
			for _, p := range c.Parts {
				fmt.Fprintf(&desc, "%s/%s ", c.Role, p.Text)
			}
		}
		m.inputs = append(m.inputs, desc.String())
		if len(m.inputs) > 2 {
			yield(nil, fmt.Errorf("unexpected additional request"))
			return
		}
		answer := "first"
		if len(m.inputs) == 2 {
			answer = "second"
		}
		yield(&model.LLMResponse{Content: genai.NewContentFromText(answer, genai.RoleModel), FinishReason: genai.FinishReasonStop, TurnComplete: true}, nil)
	}
}

// The official workflow re-enters the same chat agent
// only on a host verdict, after reading the original final event back.
func TestGoalWorkflowHistory(t *testing.T) {
	ctx := t.Context()
	svc := session.InMemoryService()
	_, err := svc.Create(ctx, &session.CreateRequest{AppName: "app", UserID: "u", SessionID: "s"})
	if err != nil {
		t.Fatal(err)
	}
	m := &goalChatFixture{}
	evaluations := 0
	root := newGoalFixture(t, llmagent.Config{Name: "lead", Model: m}, &evaluations, func(c agent.Context, ans string) error {
		s, err := svc.Get(c, &session.GetRequest{AppName: "app", UserID: "u", SessionID: "s"})
		if err != nil {
			return err
		}
		for ev := range s.Session.Events().All() {
			if ev.Author == "lead" && ev.InvocationID == c.InvocationID() && ev.Branch == "" && ev.IsolationScope == "" && ev.IsFinalResponse() && ev.Content != nil && ev.Content.Parts[0].Text == ans {
				return nil
			}
		}
		return fmt.Errorf("answer not yet durable: %q", ans)
	})
	r, err := continuation.New(runner.Config{AppName: "app", Agent: root, SessionService: svc})
	if err != nil {
		t.Fatal(err)
	}
	for _, err := range r.Run(ctx, "u", "s", genai.NewContentFromText("start", genai.RoleUser), agent.RunConfig{StreamingMode: agent.StreamingModeSSE, MaxLLMCalls: 3}) {
		if err != nil {
			t.Fatal(err)
		}
	}
	if evaluations != 2 || len(m.inputs) != 2 || m.inputs[1] != "user/start model/first user/For context: user/[goal_judge] said: continue " {
		t.Fatalf("evaluations=%d, inputs=%q", evaluations, m.inputs)
	}
}

func newGoalFixture(t *testing.T, cfg llmagent.Config, evaluations *int, check func(agent.Context, string) error) agent.Agent {
	t.Helper()

	root, err := goalflow.New(cfg, &goalflow.Plan{Continuations: *evaluations, Limit: 1, Evaluate: func(ctx context.Context, ans string) (string, error) {
		if err := check(ctx.(agent.Context), ans); err != nil {
			return "", err
		}
		(*evaluations)++
		if ans == "first" && *evaluations == 1 {
			return "continue", nil
		}
		return "", nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func TestGoalWorkflowFailureStopsBeforeReentry(t *testing.T) {
	for _, kind := range []string{"judge_error", "limit_reached", "canceled"} {
		t.Run(kind, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			svc := session.InMemoryService()
			if _, err := svc.Create(ctx, &session.CreateRequest{AppName: "app", UserID: "u", SessionID: "s"}); err != nil {
				t.Fatal(err)
			}
			m := &goalChatFixture{}
			judgeFailure := errors.New("verdict not committed")
			want := judgeFailure
			p := &goalflow.Plan{Limit: 1, Evaluate: func(context.Context, string) (string, error) {
				if kind == "judge_error" {
					return "continue", judgeFailure
				}
				if kind == "canceled" {
					cancel()
				}
				return "continue", nil
			}}
			switch kind {
			case "limit_reached":
				p.Continuations = 1
				want = harness.ErrExecutionConflict
			case "canceled":
				want = context.Canceled
			}
			root, err := goalflow.New(llmagent.Config{Name: "lead", Model: m}, p)
			if err != nil {
				t.Fatal(err)
			}
			r, err := continuation.New(runner.Config{AppName: "app", Agent: root, SessionService: svc})
			if err != nil {
				t.Fatal(err)
			}
			var failure error
			for e, runErr := range r.Run(ctx, "u", "s", genai.NewContentFromText("start", genai.RoleUser), agent.RunConfig{MaxLLMCalls: 2}) {
				if runErr != nil {
					failure = runErr
					break
				}
				if e != nil && e.Author == "goal_judge" {
					t.Fatal("continued after evaluation failed")
				}
			}
			if len(m.inputs) != 1 || !errors.Is(errors.Join(ctx.Err(), failure), want) {
				t.Fatalf("requests=%d failure=%v want=%v", len(m.inputs), failure, want)
			}
		})
	}
}
