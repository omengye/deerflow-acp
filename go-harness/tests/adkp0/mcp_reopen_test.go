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

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/guard"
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
	"strings"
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
	pool := openPool(t, os.Getenv("ADKP0_DB"))
	host := guard.Config{AppName: "deerflow", UserID: "user", NativeSessionID: "session"}
	if os.Getenv("ADK_P0_NATIVE_ONLY") != "1" {
		decision := harness.AllowOnce
		if phase == "deny" {
			decision = harness.RejectOnce
		}
		host = hostConfig(t, pool, phase == "pause", "fixture_b", decision)
	} else if phase == "pause" {
		createSession(t, db)
	}
	endpoint := os.Getenv("ADKP0_MCP")
	binding := endpoint + "#" + os.Getenv("ADKP0_GEN")
	var msg *genai.Content
	var before int
	var invocation string
	if phase == "pause" {
		msg = genai.NewContentFromText("run ABC", genai.RoleUser)
	} else {
		events := mcpEvents(t, db, host)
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
	cfg := runner.Config{Agent: root, AppName: host.AppName, SessionService: db}
	var gates *guard.Guard
	var finish func()
	if os.Getenv("ADK_P0_NATIVE_ONLY") != "1" {
		host.Source = func(ctx agent.ReadonlyContext, name string) (guard.Source, error) {
			tools, err := set.Tools(ctx)
			if err != nil {
				return guard.Source{}, err
			}
			for _, item := range tools {
				if item.Name() != name {
					continue
				}
				digest, err := guard.Definition(item)
				return guard.Source{Server: "fixture", Original: strings.TrimPrefix(name, "fixture_"), Binding: binding, Generation: os.Getenv("ADKP0_GEN"), Definition: digest}, err
			}
			return guard.Source{}, harness.ErrResourcesWaiting
		}
		var start *plugin.Plugin
		start, finish = mcpAccounting(t, pool, &host, phase == "pause")
		gates, err = guard.New(host)
		if err != nil {
			t.Fatal(err)
		}
		cfg.PluginConfig.Plugins = []*plugin.Plugin{start, gates.Plugin()}
	}
	r, err := runner.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var answer string
	var tokens int32
	for event, err := range r.Run(t.Context(), host.UserID, host.NativeSessionID, msg, agent.RunConfig{StreamingMode: agent.StreamingModeSSE, MaxLLMCalls: 2}) {
		if err != nil {
			if phase == "mismatch" && errors.Is(err, harness.ErrResourcesWaiting) {
				after := mcpEvents(t, db, host)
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
	if gates != nil {
		if err := gates.Err(); err != nil {
			t.Fatal(err)
		}
		finish()
	}
	if tokens != 12 {
		t.Errorf("GAP: token accounting=%d want 12", tokens)
	}
	if phase == "pause" {
		mcpConfirmation(t, mcpEvents(t, db, host))
		if answer != "" {
			t.Errorf("unexpected response before authorization: %q", answer)
		}
	} else if answer != "done" {
		t.Errorf("GAP: final answer=%q", answer)
	}
}

func mcpEvents(t *testing.T, s session.Service, host guard.Config) session.Events {
	t.Helper()
	loaded, err := s.Get(t.Context(), &session.GetRequest{AppName: host.AppName, UserID: host.UserID, SessionID: host.NativeSessionID})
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
