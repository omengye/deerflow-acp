package eino

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	legacy "github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	durablebudget "github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/provider"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/sessiondb"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
	"github.com/omengye/deerflow-acp/go-harness/internal/modelstreamtest"
	"github.com/tidwall/gjson"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool/toolconfirmation"
	"google.golang.org/genai"
)

func adkTextFixture(t *testing.T, check func(string) string) string {
	t.Helper()
	server := httptest.NewServer(modelstreamtest.RequireStreaming(t, func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		if gjson.GetBytes(raw, "tools").Exists() {
			t.Error("unexpected tools")
		}
		answer := check(string(raw))
		err = modelstreamtest.WriteCompletion(w, map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": answer}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 2, "total_tokens": 12},
		})
		if err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func TestADKCompactionSQLite(t *testing.T) {
	for _, tt := range []struct {
		name                      string
		tokens, messages, trigger int
	}{
		{"messages", 10000, 7, 1},
		{"tokens", 900, 0, 900},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "adk.db")
			open := func() (*sql.DB, session.Service) {
				pool, err := sql.Open("sqlite", path)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { pool.Close() })
				svc, err := sessiondb.New(pool)
				if err != nil {
					t.Fatal(err)
				}
				return pool, svc
			}
			pool, svc := open()
			_, ledger, req, scope := durableFixture(t, "compact", harness.BudgetLimits{MaxModelCalls: 4, MaxTokens: 25000})
			ctx := durablebudget.WithScope(t.Context(), scope)
			seed, err := svc.Create(ctx, &session.CreateRequest{AppName: "df", UserID: "u", SessionID: "s"})
			if err != nil {
				t.Fatal(err)
			}
			base := time.Now().Add(-time.Minute)
			for n := 0; n < 6; n++ {
				e := session.NewEvent(ctx, fmt.Sprint(n/2))
				e.Timestamp = base.Add(time.Duration(n) * time.Second)
				if n%2 == 0 {
					e.Author = "user"
					e.Content = genai.NewContentFromText(fmt.Sprintf("old question %d", n), genai.RoleUser)
				} else {
					e.Author = "lead"
					e.Content = genai.NewContentFromText(fmt.Sprintf("old answer %d", n), genai.RoleModel)
					e.UsageMetadata = &genai.GenerateContentResponseUsageMetadata{PromptTokenCount: 1000}
					if n == 1 {
						e.Content.Parts = append(e.Content.Parts, &genai.Part{Thought: true, Text: "private-thought"})
						e.CustomMetadata = map[string]any{provider.HistoryKey: "opaque-private"}
					}
				}
				if err = svc.AppendEvent(ctx, seed.Session, e); err != nil {
					t.Fatal(err)
				}
			}
			var summaries, calls atomic.Int32
			url := adkTextFixture(t, func(raw string) string {
				if strings.Contains(raw, "private-thought") || strings.Contains(raw, "opaque-private") {
					t.Errorf("leaked private history: %s", raw)
				}
				if strings.Contains(raw, "compact factual handoff") {
					summaries.Add(1)
					if !strings.Contains(raw, "old question 0") || strings.Contains(raw, "old answer 5") || strings.Contains(raw, "fresh question") || gjson.Get(raw, "max_completion_tokens").Int() != 2048 {
						t.Errorf("unsafe compaction request: %s", raw)
					}
					return "retained handoff"
				}
				calls.Add(1)
				if strings.Contains(raw, "old question 0") || !strings.Contains(raw, "retained handoff") || !strings.Contains(raw, "old answer 5") || !strings.Contains(raw, "fresh question") {
					t.Errorf("unexpected compacted history: %s", raw)
				}
				return "fresh answer"
			})
			e := &Engine{config: Config{Model: "test", BaseURL: url, BudgetLedger: ledger, Compaction: harness.CompactionConfig{Enabled: true, ContextTokens: tt.tokens, ContextMessages: tt.messages, KeepRecentMessages: 2}}}
			admission, err := e.Admit(&req)
			if err != nil {
				t.Fatal(err)
			}
			run := func(next string) {
				t.Helper()
				b, err := e.BindADK(ctx, req, admission, RunExtensions{}, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer func() {
					if err := b.Cleanup(); err != nil {
						t.Error(err)
					}
				}()
				if err = b.CheckHistory(ctx, svc, "df", "u", "s"); err != nil {
					t.Fatal(err)
				}
				if b.Compaction == nil || b.Compaction.TokenThreshold != tt.trigger && next == "fresh question" {
					t.Fatalf("wrong trigger: %+v", b.Compaction)
				}
				cfg := llmagent.Config{Name: "lead"}
				if err = provider.Model(ctx, admission.Route, &cfg); err != nil {
					t.Fatal(err)
				}
				root, err := llmagent.New(cfg)
				if err != nil {
					t.Fatal(err)
				}
				r, err := runner.New(runner.Config{Agent: root, AppName: "df", SessionService: svc, Compaction: b.Compaction})
				if err != nil {
					t.Fatal(err)
				}
				for _, err := range r.Run(ctx, "u", "s", genai.NewContentFromText(next, genai.RoleUser), agent.RunConfig{StreamingMode: agent.StreamingModeSSE, MaxLLMCalls: 1}) {
					if err != nil {
						t.Fatal(err)
					}
				}
			}
			run("fresh question")
			if err = pool.Close(); err != nil {
				t.Fatal(err)
			}
			_, svc = open()
			history, err := svc.Get(ctx, &session.GetRequest{AppName: "df", UserID: "u", SessionID: "s"})
			if err != nil {
				t.Fatal(err)
			}
			var compacted, old int
			for ev := range history.Session.Events().All() {
				if c := ev.Actions.Compaction; c != nil {
					compacted++
					if c.CompactedContent == nil || c.CompactedContent.Parts[0].Text != "retained handoff" || ev.UsageMetadata == nil || ev.UsageMetadata.TotalTokenCount != 12 {
						t.Errorf("stored summary: %+v", ev)
					}
				}
				if ev.Content != nil && strings.HasPrefix(ev.Content.Parts[0].Text, "old ") {
					old++
				}
			}
			if compacted != 1 || old != 6 {
				t.Fatalf("compacted=%d, old=%d", compacted, old)
			}
			run("after restart")
			snap, err := ledger.Snapshot(ctx, scope.RootBudgetID)
			if err != nil || calls.Load() != 2 || summaries.Load() != 1 || snap.ModelCalls != 1 || snap.HeldTokens != 0 || snap.SpentTokens != 12 {
				t.Fatalf("calls=%d, summaries=%d, ledger=%+v err=%v", calls.Load(), summaries.Load(), snap, err)
			}
		})
	}
}

func TestADKCompactionSkipsPending(t *testing.T) {
	for _, name := range []string{toolconfirmation.FunctionCallName, "task_wait"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			svc := session.InMemoryService()
			state, err := svc.Create(ctx, &session.CreateRequest{AppName: "a", UserID: "u", SessionID: "s"})
			if err != nil {
				t.Fatal(err)
			}
			ev := session.NewEvent(ctx, "wait")
			ev.Author = "lead"
			ev.LongRunningToolIDs = []string{"receipt"}
			ev.Content = &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{ID: "receipt", Name: name}}}}
			if err = svc.AppendEvent(ctx, state.Session, ev); err != nil {
				t.Fatal(err)
			}
			if name == "task_wait" {
				task := session.NewEvent(ctx, "wait")
				task.Author = "lead"
				task.Content = &genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{ID: "receipt", Name: name, Response: map[string]any{"status": "pending"}}}}}
				if err = svc.AppendEvent(ctx, state.Session, task); err != nil {
					t.Fatal(err)
				}
			}
			check := func(wantPaused bool) {
				var b ADKBindings
				if err := b.configureCompaction(harness.CompactionConfig{Enabled: true, ContextTokens: 1}, &trackedModel{}); err != nil {
					t.Fatal(err)
				}
				if err := b.CheckHistory(ctx, svc, "a", "u", "s"); err != nil {
					t.Fatal(err)
				}
				if b.Compaction == nil {
					t.Fatal("previous summaries no longer visible")
				}
				if _, paused := b.Compaction.Summarizer.(deferSummary); paused != wantPaused {
					t.Errorf("paused=%t, want %t", paused, wantPaused)
				}
			}
			check(true)
			answer := session.NewEvent(ctx, "wait")
			answer.Author = "user"
			answer.Content = &genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{ID: "receipt", Name: name, Response: map[string]any{"confirmed": true, "status": "ready"}}}}}
			if err = svc.AppendEvent(ctx, state.Session, answer); err != nil {
				t.Fatal(err)
			}
			check(false)
		})
	}
}

func TestADKMemoryBindings(t *testing.T) {
	_, ledger, req, scope := durableFixture(t, "memory", harness.BudgetLimits{MaxModelCalls: 2, MaxTokens: 20000})
	ctx := durablebudget.WithScope(t.Context(), scope)
	var calls atomic.Int32
	url := adkTextFixture(t, func(raw string) string {
		calls.Add(1)
		if gjson.Get(raw, "model").String() != "review" || gjson.Get(raw, "max_completion_tokens").Int() != 48 || !strings.Contains(raw, "isolated") {
			t.Errorf("wrong auxiliary route or input: %s", raw)
		}
		return "ok"
	})
	e := &Engine{config: Config{Model: "test", BaseURL: "http://127.0.0.1:1", BudgetLedger: ledger, AuxiliaryModel: "private", ModelRoutes: map[string]harness.ModelRoute{"private": {Model: "review", BaseURL: url}}}}
	admission, err := e.Admit(&req)
	if err != nil {
		t.Fatal(err)
	}
	var tool, post legacy.BaseChatModel
	var ran int
	ext := RunExtensions{
		BindToolModel: func(m legacy.BaseChatModel) { tool = m },
		PostRunFactory: func(_ context.Context, m legacy.BaseChatModel) (func(context.Context, string, bool) error, error) {
			post = m
			return func(ctx context.Context, final string, room bool) error {
				if !room || final != "final" {
					t.Errorf("room=%t, final=%q", room, final)
				}
				ran++
				_, err := m.Generate(ctx, []*schema.Message{schema.SystemMessage("private model"), schema.UserMessage("isolated postrun")}, legacy.WithMaxTokens(48))
				return err
			}, nil
		},
	}
	background := interaction.WithExecutionHooks(ctx, interaction.ExecutionHooks{InputSource: &interaction.ExecutionInputSource{}})
	if _, err := e.BindADK(background, req, admission, ext, nil); err != nil || tool != nil || post != nil {
		t.Fatalf("background got foreground bindings: %v", err)
	}
	b, err := e.BindADK(ctx, req, admission, ext, nil)
	if err != nil || tool == nil || post == nil || calls.Load() != 0 {
		t.Fatalf("setup calls=%d err=%v", calls.Load(), err)
	}
	if _, err := tool.Generate(ctx, []*schema.Message{schema.UserMessage("isolated classification")}, legacy.WithMaxTokens(48)); err != nil {
		t.Fatal(err)
	}
	if err := b.PostRun(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if err := b.PostRun(ctx, "final"); err != nil {
		t.Fatal(err)
	}
	if err := b.Cleanup(); err != nil {
		t.Fatal(err)
	}
	snap, err := ledger.Snapshot(ctx, scope.RootBudgetID)
	if err != nil || calls.Load() != 2 || ran != 1 || snap.ModelCalls != 2 || snap.HeldTokens != 0 || snap.SpentTokens != 24 {
		t.Fatalf("calls=%d post=%d ledger=%+v err=%v", calls.Load(), ran, snap, err)
	}
}
