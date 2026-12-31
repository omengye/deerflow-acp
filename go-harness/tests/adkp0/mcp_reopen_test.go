package adkp0

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openai/openai-go/v3/option"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model/openaimodel"
	"google.golang.org/adk/v2/plugin"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/toolconfirmation"
	"google.golang.org/genai"
)

// This fixture models the host recipe identity, not access to any real MCP
// profile. A client-scoped connection always has a new generation on restart.
func TestMCPReopen(t *testing.T) {
	if phase := os.Getenv("ADKP0_MCP_PHASE"); phase != "" {
		mcpWorker(t, phase)
		return
	}
	for _, scenario := range []string{"approve", "deny", "replace_endpoint", "new_client_generation", "changed_schema"} {
		t.Run(scenario, func(t *testing.T) {
			var effects [3]atomic.Int32
			var chat mcpChat
			endpoint, changeSchema := serveMCP(t, &effects)
			base := chat.serve(t)
			db := filepath.Join(t.TempDir(), "sessions.sqlite")
			dispatch := func(phase, url, generation string) {
				t.Helper()
				ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMCPReopen$", "-test.v", "-test.timeout=20s")
				cmd.Env = append(os.Environ(), "ADKP0_DB="+db, "ADKP0_BASE="+base, "ADKP0_MCP="+url, "ADKP0_GEN="+generation, "ADKP0_MCP_PHASE="+phase)
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Logf("on worker failure: external effects=[%d %d %d] model calls=%d", effects[0].Load(), effects[1].Load(), effects[2].Load(), chat.count())
					t.Fatalf("worker %s: %v\n%s", phase, err, out)
				}
			}
			check := func(want [3]int32, models int) {
				t.Helper()
				got := [3]int32{effects[0].Load(), effects[1].Load(), effects[2].Load()}
				t.Logf("external effects=%v model calls=%d", got, chat.count())
				if got != want || chat.count() != models {
					t.Fatalf("GAP: want %v effects, %d model calls", want, models)
				}
				if os.Getenv("ADK_P0_NATIVE_ONLY") != "1" {
					checkMCPBudget(t, db, models)
				}
			}
			generation := "recipe-1"
			if scenario == "new_client_generation" {
				generation = "client-1"
			}
			dispatch("pause", endpoint, generation)
			check([3]int32{1, 0, 1}, 1)
			if scenario == "replace_endpoint" || scenario == "new_client_generation" || scenario == "changed_schema" {
				nextURL, nextGen := endpoint, generation
				if scenario == "replace_endpoint" {
					nextURL, _ = serveMCP(t, &effects)
				} else if scenario == "changed_schema" {
					changeSchema()
				} else {
					nextGen = "client-2"
				}
				dispatch("mismatch", nextURL, nextGen)
				check([3]int32{1, 0, 1}, 1)
				if scenario != "replace_endpoint" {
					return
				}
			}
			if scenario == "deny" {
				dispatch("deny", endpoint, generation)
				check([3]int32{1, 0, 1}, 2)
			} else {
				dispatch("approve", endpoint, generation)
				check([3]int32{1, 1, 1}, 2)
			}
			chat.check(t, scenario != "deny")
		})
	}
}

// Each worker starts from disk, reads the pending confirmation from ADK,
// executes exactly one Runner.Run and then exits. No in-memory broker survives.
func mcpWorker(t *testing.T, phase string) {
	providerIsolateEnvironment(t)
	db := openSessionDB(t, os.Getenv("ADKP0_DB"))
	endpoint := os.Getenv("ADKP0_MCP")
	binding := endpoint + "#" + os.Getenv("ADKP0_GEN")
	var msg *genai.Content
	var before int
	var invocation string
	if phase == "pause" {
		_, err := db.Create(t.Context(), &session.CreateRequest{AppName: "deerflow", UserID: "user", SessionID: "session", State: map[string]any{"source": binding}})
		if err != nil {
			t.Fatal(err)
		}
		msg = genai.NewContentFromText("run ABC", genai.RoleUser)
	} else {
		events := mcpEvents(t, db)
		before = events.Len()
		id, inv := mcpConfirmation(t, events)
		invocation = inv
		msg = &genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{
			ID: id, Name: toolconfirmation.FunctionCallName, Response: map[string]any{"confirmed": phase != "deny"},
		}}}}
	}
	llm, err := openaimodel.NewModel(t.Context(), "local", &openaimodel.ClientConfig{
		API: openaimodel.APIChatCompletions, APIKey: "fake-p0", BaseURL: os.Getenv("ADKP0_BASE"), Options: []option.RequestOption{option.WithMaxRetries(0)},
	})
	if err != nil {
		t.Fatal(err)
	}
	set := mcpTools(t, endpoint)
	root, err := llmagent.New(llmagent.Config{Name: "lead", Model: llm, Toolsets: []tool.Toolset{set}})
	if err != nil {
		t.Fatal(err)
	}
	// Client resource authority is a DeerFlow responsibility. Test that
	// ADK's ingress hook can reject a stale generation before persisting input.
	changed := errors.New("resources waiting")
	guard, err := plugin.New(plugin.Config{Name: "binding", OnUserMessageCallback: func(ctx agent.InvocationContext, _ *genai.Content) (*genai.Content, error) {
		saved, err := ctx.Session().State().Get("source")
		if err != nil {
			return nil, err
		}
		if saved != binding {
			return nil, changed
		}
		if phase == "pause" {
			return nil, nil
		}
		expected, err := ctx.Session().State().Get("schema_b")
		if err != nil {
			return nil, err
		}
		tools, err := set.Tools(agent.Promote(ctx))
		if err != nil {
			return nil, err
		}
		for _, item := range tools {
			if item.Name() != "fixture_b" {
				continue
			}
			digest, err := mcpDefinition(item)
			if err != nil {
				return nil, err
			}
			if expected == digest {
				return nil, nil
			}
		}
		return nil, changed
	}, BeforeToolCallback: func(ctx agent.Context, item tool.Tool, _ map[string]any) (map[string]any, error) {
		if item.Name() != "fixture_b" {
			return nil, nil
		}
		digest, err := mcpDefinition(item)
		if err != nil {
			return nil, err
		}
		if ctx.ToolConfirmation() == nil {
			return nil, ctx.State().Set("schema_b", digest)
		}
		expected, err := ctx.State().Get("schema_b")
		if err != nil || expected != digest {
			return nil, changed
		}
		return nil, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	cfg := runner.Config{Agent: root, AppName: "deerflow", SessionService: db}
	var meter *mcpBudget
	if os.Getenv("ADK_P0_NATIVE_ONLY") != "1" {
		var accounting *plugin.Plugin
		meter, accounting = newMCPBudget(t, os.Getenv("ADKP0_DB"), phase == "pause")
		cfg.PluginConfig.Plugins = []*plugin.Plugin{guard, accounting}
	}
	r, err := runner.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var answer string
	var tokens int32
	for event, err := range r.Run(t.Context(), "user", "session", msg, agent.RunConfig{StreamingMode: agent.StreamingModeSSE, MaxLLMCalls: 2}) {
		if err != nil {
			if phase == "mismatch" && errors.Is(err, changed) {
				after := mcpEvents(t, db)
				if after.Len() != before {
					t.Errorf("GAP: rejected approval appended %d events", after.Len()-before)
				}
				mcpConfirmation(t, after)
				return
			}
			t.Fatal(err)
		}
		if event.ErrorCode != "" {
			t.Fatalf("ADK: %s %s", event.ErrorCode, event.ErrorMessage)
		}
		if event.Partial {
			continue
		}
		if event.UsageMetadata != nil {
			tokens += event.UsageMetadata.TotalTokenCount
		}
		if event.Content == nil {
			continue
		}
		if invocation != "" && event.InvocationID != invocation {
			t.Errorf("GAP: invocation changed across approval")
		}
		for _, p := range event.Content.Parts {
			answer += p.Text
		}
	}
	if phase == "mismatch" {
		t.Fatal("GAP: accepted an approval after a resource change")
	}
	if meter != nil {
		meter.finish(t, phase == "pause")
	}
	if tokens != 12 {
		t.Errorf("GAP: token accounting=%d want 12", tokens)
	}
	if phase == "pause" {
		mcpConfirmation(t, mcpEvents(t, db))
		if answer != "" {
			t.Errorf("unexpected response before authorization: %q", answer)
		}
	} else if answer != "done" {
		t.Errorf("GAP: final answer=%q", answer)
	}
}

func mcpEvents(t *testing.T, s session.Service) session.Events {
	t.Helper()
	loaded, err := s.Get(t.Context(), &session.GetRequest{AppName: "deerflow", UserID: "user", SessionID: "session"})
	if err != nil {
		t.Fatal(err)
	}
	return loaded.Session.Events()
}

func mcpConfirmation(t *testing.T, events session.Events) (string, string) {
	t.Helper()
	var id, inv string
	for event := range events.All() {
		if event.Partial {
			t.Error("persisted a partial event")
		}
		for fc := range event.FunctionCalls() {
			if fc.Name != toolconfirmation.FunctionCallName {
				continue
			}
			original, err := toolconfirmation.OriginalCallFrom(fc)
			if err != nil {
				t.Fatal(err)
			}
			if id != "" || original.ID != "call_b" || original.Name != "fixture_b" || fc.ID == original.ID {
				t.Fatalf("invalid confirmation for %s:%s", original.ID, original.Name)
			}
			id, inv = fc.ID, event.InvocationID
		}
	}
	if id == "" || inv == "" {
		t.Fatalf("GAP: no durable confirmation in %d events", events.Len())
	}
	return id, inv
}
