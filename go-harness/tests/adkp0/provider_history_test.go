package adkp0

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/provider"
	"github.com/openai/openai-go/v3/option"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model/openaimodel"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/genai"
)

// Mirrors TestResponsesAdapterOpaqueHistorySurvivesSQLite. With store:false
// the next request must carry the encrypted reasoning item and provider item
// ID, in addition to the logical ID that links the function to its result.
func TestProviderResponsesOpaqueHistorySQLite(t *testing.T) {
	guarded := os.Getenv("ADK_P0_NATIVE_ONLY") != "1"
	t.Run("round_trip", func(t *testing.T) {
		providerIsolateEnvironment(t)
		path := filepath.Join(t.TempDir(), "provider.sqlite")
		var requests, effects atomic.Int32
		var opaque, itemID, paired atomic.Bool
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Include []string
				Store   *bool
				Input   []struct {
					Type, ID, Name, Arguments, Output string
					CallID                            string `json:"call_id"`
					Encrypted                         string `json:"encrypted_content"`
				}
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
				return
			}
			if r.URL.Path != "/v1/responses" || req.Store == nil || *req.Store || !slices.Contains(req.Include, "reasoning.encrypted_content") {
				t.Error("expected stateless Responses requests with encrypted reasoning enabled")
			}
			w.Header().Set("Content-Type", "text/event-stream")
			switch requests.Add(1) {
			case 1:
				fmt.Fprintf(w, "data: %s\n\n", `{"type":"response.completed","response":{"id":"resp1","status":"completed","output":[{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"opaque-fixture"},{"type":"function_call","id":"fc_item","call_id":"call_1","name":"lookup","arguments":"{\"path\":\"ok\"}","status":"completed"}]}}`)
			case 2:
				for i, item := range req.Input {
					if item.Type != "function_call" || item.CallID != "call_1" || item.Name != "lookup" || item.Arguments != `{"path":"ok"}` {
						continue
					}
					itemID.Store(item.ID == "fc_item")
					if i > 0 {
						prev := req.Input[i-1]
						opaque.Store(prev.Type == "reasoning" && prev.ID == "rs_1" && prev.Encrypted == "opaque-fixture")
					}
					if i+1 < len(req.Input) {
						next := req.Input[i+1]
						paired.Store(next.Type == "function_call_output" && next.CallID == item.CallID && strings.Contains(next.Output, "fixture_result"))
					}
				}
				for _, data := range providerFrames(openaimodel.APIResponses, 2, "ok") {
					fmt.Fprintf(w, "data: %s\n\n", data)
				}
			default:
				t.Error("unexpected additional model request")
			}
		}))
		defer server.Close()
		// openSessionDB registers pool.Close with the subtest. The second
		// turn cannot use the first connection, agent, model or callback.
		for i, prompt := range []string{"look up ok", "continue"} {
			if !t.Run(fmt.Sprintf("turn_%d", i+1), func(t *testing.T) {
				service := openSessionDB(t, path)
				if i == 0 {
					createSession(t, service)
				}
				providerHistoryTurn(t, service, server, prompt, guarded, &effects)
				if requests.Load() != int32(i+1) || effects.Load() != 1 {
					t.Errorf("GAP: requests=%d effects=%d after turn %d", requests.Load(), effects.Load(), i+1)
				}
			}) {
				return
			}
		}
		t.Logf("after reopen: opaque=%t itemID=%t callIDAndResult=%t", opaque.Load(), itemID.Load(), paired.Load())
		if !paired.Load() || !opaque.Load() || !itemID.Load() {
			t.Errorf("GAP: lost Responses history after SQLite reopen: opaque=%t itemID=%t callIDAndResult=%t", opaque.Load(), itemID.Load(), paired.Load())
		}
		// Re-open the same session against another endpoint. Ordinary
		// history must still be available without the private fields.
		other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil || !bytes.Contains(body, []byte("fixture_result")) || bytes.Contains(body, []byte("opaque-fixture")) ||
				bytes.Contains(body, []byte("rs_1")) || bytes.Contains(body, []byte("fc_item")) {
				t.Error("GAP: incorrect Responses history after changing endpoint")
			}
			requests.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			for _, data := range providerFrames(openaimodel.APIResponses, 2, "ok") {
				fmt.Fprintf(w, "data: %s\n\n", data)
			}
		}))
		defer other.Close()
		providerHistoryTurn(t, openSessionDB(t, path), other, "new endpoint", guarded, &effects)
		if requests.Load() != 3 || effects.Load() != 1 {
			t.Errorf("GAP: requests=%d effects=%d after changing endpoint", requests.Load(), effects.Load())
		}
	})
}

func providerHistoryTurn(t *testing.T, service session.Service, server *httptest.Server, prompt string, guarded bool, effects *atomic.Int32) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	type input struct {
		Path string `json:"path"`
	}
	type result struct {
		Value string `json:"value"`
	}
	lookup, err := functiontool.New(functiontool.Config{Name: "lookup", Description: "Read a test value."}, func(ctx agent.Context, in input) (result, error) {
		effects.Add(1)
		ctx.Actions().SkipSummarization = true
		return result{"fixture_result"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := llmagent.Config{Name: "probe", Tools: []tool.Tool{lookup}}
	client := openaimodel.ClientConfig{API: openaimodel.APIResponses, APIKey: "fake-p0", BaseURL: server.URL + "/v1", HTTPClient: server.Client()}
	if guarded {
		if err := provider.Configure(&client, "local-fixture", &cfg); err != nil {
			t.Fatal(err)
		}
	} else {
		client.Options = []option.RequestOption{option.WithMaxRetries(0), option.WithJSONSet("store", false), option.WithJSONSet("include", []string{"reasoning.encrypted_content"})}
	}
	cfg.Model, err = openaimodel.NewModel(ctx, "local-fixture", &client)
	if err != nil {
		t.Fatal(err)
	}
	a, err := llmagent.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	run, err := runner.New(runner.Config{AppName: "deerflow", Agent: a, SessionService: service})
	if err != nil {
		t.Fatal(err)
	}
	for e, err := range run.Run(ctx, "user", "session", genai.NewContentFromText(prompt, genai.RoleUser), agent.RunConfig{StreamingMode: agent.StreamingModeSSE, MaxLLMCalls: 1}) {
		if err != nil {
			t.Fatalf("GAP: Responses turn: %v", err)
		}
		b, err := json.Marshal(e.Content)
		if err != nil || bytes.Contains(b, []byte("opaque-fixture")) {
			t.Error("GAP: private item must not become conversation content")
		}
	}
}
