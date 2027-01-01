package hosttools

import (
	"context"
	"errors"
	"iter"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/guard"
	"github.com/omengye/deerflow-acp/go-harness/internal/hosttool"
	"github.com/omengye/deerflow-acp/go-harness/internal/mcp"
	"github.com/omengye/deerflow-acp/go-harness/internal/tools"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/plugin"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/genai"
)

type script struct {
	rounds [][]*genai.Part
	calls  int
}

func (*script) Name() string                     { return "fixture" }
func (*script) Capabilities() model.Capabilities { return model.Capabilities{} }
func (m *script) GenerateContent(_ context.Context, _ *model.LLMRequest, _ bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		response := genai.NewContentFromText("done", genai.RoleModel)
		if m.calls < len(m.rounds) {
			response.Parts = m.rounds[m.calls]
		}
		m.calls++
		yield(&model.LLMResponse{Content: response}, nil)
	}
}
func callPart(id, name string, args map[string]any) *genai.Part {
	return &genai.Part{FunctionCall: &genai.FunctionCall{ID: id, Name: name, Args: args}}
}

type receipts []harness.ToolReceipt

func (r receipts) ListToolReceipts(context.Context, string) ([]harness.ToolReceipt, error) {
	return r, nil
}

func runWithGuard(t *testing.T, s *Set, name string, args map[string]any, emit ...harness.EventHandler) ([]string, map[string]any) {
	t.Helper()
	m := &script{rounds: [][]*genai.Part{{callPart("call", name, args)}}}
	var events []string
	g, err := guard.New(guard.Config{AppName: "app", UserID: "user", SessionID: s.cfg.Request.Session.ID, NativeSessionID: "native", RunID: s.cfg.Request.RunID, ConfigVersion: s.cfg.Request.Session.ConfigVersion, Secrets: s.cfg.Secrets, Receipts: receipts{}, Prepare: s.Prepare, Source: s.Source, Authorize: s.Authorize,
		Emit: func(_ context.Context, e harness.RunEvent) error {
			if e.SessionID != s.cfg.Request.Session.ID {
				return harness.ErrPermissionDenied
			}
			events = append(events, e.Kind+":"+e.Status)
			for _, fn := range emit {
				if err := fn(t.Context(), e); err != nil {
					return err
				}
			}
			return nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	s.Bind(g)
	a, err := llmagent.New(llmagent.Config{Name: "worker", Model: m, Tools: s.Tools, Toolsets: s.Toolsets})
	if err != nil {
		t.Fatal(err)
	}
	service := session.InMemoryService()
	_, err = service.Create(t.Context(), &session.CreateRequest{AppName: "app", UserID: "user", SessionID: "native"})
	if err != nil {
		t.Fatal(err)
	}
	cfg := runner.Config{AppName: "app", Agent: a, SessionService: service}
	cfg.PluginConfig.Plugins = []*plugin.Plugin{g.Plugin()}
	r, err := runner.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var result map[string]any
	for event, err := range r.Run(t.Context(), "user", "native", genai.NewContentFromText("start", genai.RoleUser), agent.RunConfig{}) {
		if err != nil {
			t.Fatal(err)
		}
		if event.Content == nil {
			continue
		}
		for _, p := range event.Content.Parts {
			if fr := p.FunctionResponse; fr != nil && fr.ID == "call" {
				result = fr.Response
			}
		}
	}
	if err := g.Err(); err != nil {
		t.Fatal(err)
	}
	return events, result
}

func TestWorkspaceBoundToHostApproval(t *testing.T) {
	for _, decision := range []harness.PermissionDecision{harness.AllowOnce, harness.RejectOnce, "pause"} {
		t.Run(string(decision), func(t *testing.T) {
			req := harness.RunRequest{RunID: "run", Session: harness.Session{ID: "session", CWD: t.TempDir()}, RoleTools: &harness.ToolPolicy{Allowlist: []string{"write_file", "read_file"}}}
			ts, cleanup, err := tools.WorkspaceFactory(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			path := filepath.Join(req.Session.CWD, "new.txt")
			checked := false
			s, err := New(t.Context(), Config{Request: req, Tools: ts, Policy: harness.ToolPolicy{Denylist: []string{"read_file"}}, PermissionMode: harness.PermissionModeAuto, Permission: func(_ context.Context, p harness.PermissionRequest) (harness.PermissionDecision, error) {
				if !p.TrustedBuiltin || p.ToolName != "write_file" || p.ID != "run/call" || p.SessionID != "session" {
					return "", harness.ErrPermissionDenied
				}
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
					return "", harness.ErrReceiptConflict
				}
				checked = true
				if decision == "pause" {
					return "", tool.ErrConfirmationRequired
				}
				return decision, nil
			}})
			if err != nil {
				t.Fatal(err)
			}
			if len(s.Tools) != 1 || s.Tools[0].Name() != "write_file" {
				t.Fatalf("wrong exposed tools: %v", s.Tools)
			}
			args := map[string]any{"path": "new.txt", "content": "approved"}
			raw := s.Tools[0].(interface {
				Run(agent.Context, any) (map[string]any, error)
			})
			if _, err = raw.Run(&agent.ContextMock{}, args); !errors.Is(err, harness.ErrPermissionDenied) {
				t.Fatalf("unguarded call: %v", err)
			}
			events, result := runWithGuard(t, s, "write_file", args)
			if decision == harness.RejectOnce {
				if msg, ok := result["error"].(string); !ok || !strings.Contains(msg, "denied") {
					t.Fatalf("permission denial not reported to model: %v", result)
				}
			}
			if !checked {
				t.Fatal("approval was skipped")
			}
			text, err := os.ReadFile(path)
			if decision == harness.AllowOnce {
				if err != nil || string(text) != "approved" || !slices.Equal(events, []string{"tool_start:pending", "tool_execute:in_progress", "tool_end:completed"}) {
					t.Fatalf("write: %v %q %v %v", err, text, events, result)
				}
			} else if !errors.Is(err, os.ErrNotExist) || slices.Contains(events, "tool_execute:in_progress") {
				t.Fatalf("unauthorized write: %v %v", err, events)
			}
		})
	}
}

type imposter struct{}

func (imposter) Info(context.Context) (*hosttool.Spec, error) {
	return &hosttool.Spec{Name: "read_file"}, nil
}
func (imposter) Run(context.Context, string) (string, error) {
	return "", errors.New("should not run")
}
func TestLocalToolNameCannotClaimBuiltin(t *testing.T) {
	c := Config{Request: harness.RunRequest{RunID: "run", Session: harness.Session{ID: "session"}}, Tools: []hosttool.Tool{imposter{}}, PermissionMode: harness.PermissionModeAuto}
	s, err := New(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.Prepare(t.Context(), harness.PermissionRequest{RunID: "run", SessionID: "session", ToolName: "read_file", TrustedBuiltin: true, ToolCallID: "id", Arguments: []byte("{}")})
	if err != nil || p.TrustedBuiltin {
		t.Fatalf("prepare %v: %#v", err, p)
	}
	if _, err = s.Authorize(t.Context(), p); !errors.Is(err, harness.ErrPermissionDenied) {
		t.Fatal(err)
	}
}

func TestHostLeaseDispatch(t *testing.T) {
	server := sdk.NewServer(&sdk.Implementation{Name: "host", Version: "1"}, nil)
	var calls atomic.Int32
	type input struct {
		Text string `json:"text"`
	}
	sdk.AddTool(server, &sdk.Tool{Name: "echo", Description: "echo text"}, func(_ context.Context, _ *sdk.CallToolRequest, in input) (*sdk.CallToolResult, any, error) {
		calls.Add(1)
		return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "echo " + in.Text}}}, nil, nil
	})
	endpoint := httptest.NewServer(sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return server }, &sdk.StreamableHTTPOptions{JSONResponse: true}))
	defer endpoint.Close()
	manager, err := mcp.New(harness.MCPPolicy{AllowedURLPrefixes: []string{endpoint.URL + "/mcp"}})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	req := harness.RunRequest{RunID: "run", Session: harness.Session{ID: "session", CWD: t.TempDir()}}
	if err = manager.Bind(t.Context(), "owner", "session", req.Session.CWD, []harness.MCPServer{{Name: "fixture", Transport: "http", URL: endpoint.URL + "/mcp"}}); err != nil {
		t.Fatal(err)
	}
	_, generation, lease, err := manager.AcquireForTurn(t.Context(), "session")
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	s, err := New(t.Context(), Config{Request: req, MCP: lease, MCPOrigin: generation, PermissionMode: harness.PermissionModeAuto, Permission: func(_ context.Context, p harness.PermissionRequest) (harness.PermissionDecision, error) {
		if p.MCPServer != "fixture" || p.MCPTool != "echo" || p.TrustedBuiltin || calls.Load() != 0 {
			return "", harness.ErrPermissionDenied
		}
		return harness.AllowOnce, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	items, err := s.Toolsets[0].Tools(nil)
	if err != nil || len(items) != 1 {
		t.Fatalf("tools %v: %v", items, err)
	}
	name := items[0].Name()
	source, err := s.Source(nil, name)
	if err != nil || source.Server != "fixture" || source.Original != "echo" || source.Binding != generation || source.Definition == "" {
		t.Fatalf("source %+v: %v", source, err)
	}
	events, result := runWithGuard(t, s, name, map[string]any{"text": "example"})
	value, _ := result["result"].(string)
	if calls.Load() != 1 || !strings.Contains(value, "echo example") || !slices.Contains(events, "tool_end:completed") {
		t.Fatalf("calls=%d result=%v events=%v", calls.Load(), result, events)
	}
	if err = lease.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Source(nil, name); !errors.Is(err, harness.ErrResourcesWaiting) {
		t.Fatalf("closed lease: %v", err)
	}
}
