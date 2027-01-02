package googleadk

import (
	"context"
	"iter"
	"path/filepath"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/sessiondb"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

type captureLLM struct {
	seen []*genai.Content
}

func (*captureLLM) Name() string                     { return "capture" }
func (*captureLLM) Capabilities() model.Capabilities { return model.Capabilities{} }
func (m *captureLLM) GenerateContent(_ context.Context, req *model.LLMRequest, _ bool) iter.Seq2[*model.LLMResponse, error] {
	m.seen = append([]*genai.Content(nil), req.Contents...)
	return func(yield func(*model.LLMResponse, error) bool) {
		yield(&model.LLMResponse{
			Content:      genai.NewContentFromText("checked state", genai.RoleModel),
			TurnComplete: true,
			FinishReason: genai.FinishReasonStop,
		}, nil)
	}
}

func TestStoppedRecoverySessionsPreservesOrphanedCallsInSQLiteRunner(t *testing.T) {
	ctx := t.Context()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "recovery.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rawSvc, err := sessiondb.New(db.DB())
	if err != nil {
		t.Fatal(err)
	}
	created, err := rawSvc.Create(ctx, &session.CreateRequest{AppName: "app", UserID: "u", SessionID: "s"})
	if err != nil {
		t.Fatal(err)
	}
	// Persist an orphaned tool call (no FunctionResponse) from an interrupted turn.
	ev1 := session.NewEvent(ctx, "inv-old")
	ev1.Author = "user"
	ev1.Content = genai.NewContentFromText("run command", genai.RoleUser)
	if err := rawSvc.AppendEvent(ctx, created.Session, ev1); err != nil {
		t.Fatal(err)
	}
	ev2 := session.NewEvent(ctx, "inv-old")
	ev2.Author = "lead"
	ev2.Content = &genai.Content{
		Role: genai.RoleModel,
		Parts: []*genai.Part{{
			FunctionCall: &genai.FunctionCall{ID: "orphan-1", Name: "execute", Args: map[string]any{"script": "echo hi"}},
		}},
	}
	if err := rawSvc.AppendEvent(ctx, created.Session, ev2); err != nil {
		t.Fatal(err)
	}

	llm := &captureLLM{}
	a, err := llmagent.New(llmagent.Config{Name: "lead", Model: llm})
	if err != nil {
		t.Fatal(err)
	}
	r, err := runner.New(runner.Config{
		AppName:        "app",
		Agent:          a,
		SessionService: stoppedRecoverySessions{Service: rawSvc},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, err := range r.Run(ctx, "u", "s", genai.NewContentFromText("continue", genai.RoleUser), agent.RunConfig{MaxLLMCalls: 1}) {
		if err != nil {
			t.Fatal(err)
		}
	}

	// Verify the model received BOTH the orphaned call AND its synthetic interrupted response.
	var sawCall, sawSynthResp bool
	for _, c := range llm.seen {
		if c == nil {
			continue
		}
		for _, p := range c.Parts {
			if p == nil {
				continue
			}
			if p.FunctionCall != nil && p.FunctionCall.ID == "orphan-1" {
				sawCall = true
			}
			if p.FunctionResponse != nil && p.FunctionResponse.ID == "orphan-1" {
				if msg, _ := p.FunctionResponse.Response["error"].(string); strings.Contains(msg, "Interrupted") {
					sawSynthResp = true
				}
			}
		}
	}
	if !sawCall || !sawSynthResp {
		t.Fatalf("expected orphaned call and synthetic interrupted response in LLM request: call=%v resp=%v contents=%+v", sawCall, sawSynthResp, llm.seen)
	}

	// Verify SQLite history was NOT polluted with any synthetic FunctionResponse event.
	reloaded, err := rawSvc.Get(ctx, &session.GetRequest{AppName: "app", UserID: "u", SessionID: "s"})
	if err != nil {
		t.Fatal(err)
	}
	for ev := range reloaded.Session.Events().All() {
		if strings.HasPrefix(ev.ID, "stopped-recovery-") {
			t.Fatalf("synthetic recovery event leaked into SQLite: %+v", ev)
		}
	}
}
