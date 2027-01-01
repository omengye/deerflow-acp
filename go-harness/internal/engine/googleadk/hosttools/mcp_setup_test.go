package hosttools

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/guard"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
	"github.com/omengye/deerflow-acp/go-harness/internal/mcp"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/plugin"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/toolconfirmation"
	"google.golang.org/genai"
)

func desktopFixture(t *testing.T, endpoint string) (Config, func(string)) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "config"), 0700); err != nil {
		t.Fatal(err)
	}
	save := func(data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "config", "client-mcp-servers.json"), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	save(fmt.Sprintf(`[{"name":"fixture","type":"http","url":%q}]`, endpoint))
	manager, err := mcp.New(harness.MCPPolicy{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	manager.SetDesktopProfile(dir)
	if err = manager.Bind(t.Context(), "owner", "session", dir, []harness.MCPServer{{Name: "fixture", Transport: "http", URL: endpoint}}); err != nil {
		t.Fatal(err)
	}
	_, origin, lease, err := manager.AcquireForTurn(t.Context(), "session")
	if err != nil || lease == nil {
		t.Fatalf("acquire: %v", err)
	}
	t.Cleanup(func() { _ = lease.Close() })
	return Config{Request: harness.RunRequest{RunID: "run", Session: harness.Session{ID: "session", CWD: dir}}, MCP: lease, MCPOrigin: origin, PermissionMode: harness.PermissionModeAsk}, save
}

func TestMCPDesktopDiscoverySetupFailure(t *testing.T) {
	var attempts atomic.Int32
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		http.Error(w, "private-fixture-key", http.StatusServiceUnavailable)
	}))
	defer endpoint.Close()
	cfg, save := desktopFixture(t, endpoint.URL+"/mcp")
	cfg.Permission = func(_ context.Context, p harness.PermissionRequest) (harness.PermissionDecision, error) {
		if p.TrustedBuiltin && p.ToolName == "mcp_discover" {
			return harness.AllowOnce, nil
		}
		return "", harness.ErrPermissionDenied
	}
	s, err := New(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	events, reply := runWithGuard(t, s, "mcp_discover", map[string]any{"server": "fixture"})
	if attempts.Load() == 0 || !slices.Contains(events, "tool_end:completed") || len(reply) != 2 || reply["status"] != "MCP discovery unavailable" || fmt.Sprint(reply["matches"]) != "[]" {
		t.Fatalf("events=%v reply=%v attempts=%d", events, reply, attempts.Load())
	}
	request := harness.PermissionRequest{ToolName: "mcp_discover", Arguments: []byte(`{"server":"fixture"}`)}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if reply, err = s.remote.search(ctx, request, nil); !errors.Is(err, context.Canceled) || reply != nil {
		t.Fatalf("cancel: %v %v", reply, err)
	}
	save("[]")
	if reply, err = s.remote.search(t.Context(), request, nil); !errors.Is(err, harness.ErrPermissionDenied) || reply != nil {
		t.Fatalf("revoked: %v %v", reply, err)
	}
}

func TestMCPDesktopConfirmationRevocation(t *testing.T) {
	var effects atomic.Int32
	server := sdk.NewServer(&sdk.Implementation{Name: "fixture", Version: "1"}, nil)
	sdk.AddTool(server, &sdk.Tool{Name: "probe"}, func(context.Context, *sdk.CallToolRequest, struct{}) (*sdk.CallToolResult, any, error) {
		effects.Add(1)
		return nil, map[string]bool{"done": true}, nil
	})
	endpoint := httptest.NewServer(sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return server }, &sdk.StreamableHTTPOptions{JSONResponse: true}))
	defer endpoint.Close()
	cfg, save := desktopFixture(t, endpoint.URL+"/mcp")
	if err := cfg.MCP.Discover(t.Context(), "fixture"); err != nil {
		t.Fatal(err)
	}
	name := cfg.MCP.Catalog()[0].Tools[0].Name
	svc := session.InMemoryService()
	if _, err := svc.Create(t.Context(), &session.CreateRequest{AppName: "app", UserID: "user", SessionID: "session"}); err != nil {
		t.Fatal(err)
	}
	m := &script{rounds: [][]*genai.Part{{callPart("call", name, map[string]any{})}}}
	var confirmation string
	var pending harness.ToolReceipt
	var ends []harness.RunEvent
	var asked, dispatches int
	cfg.Permission = func(_ context.Context, p harness.PermissionRequest) (harness.PermissionDecision, error) {
		asked++
		if p.ToolName != name || p.MCPServer != "fixture" {
			return "", harness.ErrPermissionDenied
		}
		return "", tool.ErrConfirmationRequired
	}
	run := func(ctx context.Context, msg *genai.Content) error {
		t.Helper()
		s, err := New(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		g, err := guard.New(guard.Config{AppName: "app", UserID: "user", RunID: "run", SessionID: "session", Sessions: svc, Receipts: receipts{pending}, Prepare: s.Prepare, Source: s.Source, Authorize: s.Authorize,
			Emit: func(_ context.Context, e harness.RunEvent) error {
				switch e.Kind {
				case "tool_start":
					pending = harness.ToolReceipt{SessionID: e.SessionID, RunID: e.RunID, ToolName: e.ToolName, ToolCallID: e.ToolCallID, State: harness.ReceiptPending, ArgumentsDigest: fmt.Sprintf("%x", sha256.Sum256(e.Arguments))}
				case "tool_execute":
					dispatches++
				case "tool_end":
					ends = append(ends, e)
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
		rc := runner.Config{AppName: "app", Agent: a, SessionService: svc}
		rc.PluginConfig.Plugins = []*plugin.Plugin{g.Plugin()}
		r, err := runner.New(rc)
		if err != nil {
			t.Fatal(err)
		}
		for ev, err := range r.Run(ctx, "user", "session", msg, agent.RunConfig{}) {
			if err != nil {
				return errors.Join(g.Err(), err)
			}
			for fc := range ev.FunctionCalls() {
				if fc.Name == toolconfirmation.FunctionCallName {
					confirmation = fc.ID
				}
			}
		}
		return g.Err()
	}
	if err := run(t.Context(), genai.NewContentFromText("start", genai.RoleUser)); err != nil || confirmation == "" || pending.State != harness.ReceiptPending || asked != 1 {
		t.Fatalf("start: %v, confirmation=%q receipt=%v", err, confirmation, pending)
	}
	resume := func(server string) error {
		target := interaction.PermissionResume{GrantID: "grant", IntentID: "run/call", IntentVersion: 1, Decision: harness.AllowOnce, MCPServer: server}
		ctx := interaction.WithExecutionHooks(t.Context(), interaction.ExecutionHooks{Targets: map[string]interaction.PermissionResume{confirmation: target}})
		return run(ctx, &genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{Name: toolconfirmation.FunctionCallName, ID: confirmation, Response: map[string]any{"confirmed": true}}}}})
	}
	// Only a well-formed profile that explicitly removed this server from
	// the original binding is evidence. A malformed profile and endpoint
	// replacement both fence dispatch without closing the pending receipt.
	for _, settings := range []string{"{", fmt.Sprintf(`[{"name":"fixture","type":"http","url":%q}]`, endpoint.URL+"/other")} {
		save(settings)
		if err := resume("fixture"); !errors.Is(err, harness.ErrResourcesWaiting) || len(ends) != 0 {
			t.Fatalf("changed profile: %v ends=%v", err, ends)
		}
	}
	save("[]")
	if cfg.MCP.DesktopGrantRemoved("new-generation", "fixture") {
		t.Fatal("other generation closed an old grant")
	}
	if err := resume("other"); !errors.Is(err, harness.ErrResourcesWaiting) || len(ends) != 0 {
		t.Fatalf("other server: %v ends=%v", err, ends)
	}
	for _, state := range []harness.ReceiptState{harness.ReceiptStarted, harness.ReceiptUncertain} {
		pending.State = state
		if err := resume("fixture"); !errors.Is(err, harness.ErrReconciliationRequired) || len(ends) != 0 {
			t.Fatalf("must reconcile %s: %v ends=%v", state, err, ends)
		}
	}
	pending.State = harness.ReceiptPending
	if err := resume("fixture"); !errors.Is(err, harness.ErrResourcesWaiting) || len(ends) != 1 || ends[0].ToolCallID != "call" || ends[0].Status != "failed" || ends[0].Receipt == nil || ends[0].Receipt.State != harness.ReceiptNotExecuted {
		t.Fatalf("removed: %v ends=%v", err, ends)
	}
	if effects.Load() != 0 || asked != 1 || dispatches != 0 || m.calls != 1 {
		t.Fatalf("effects=%d asked=%d dispatches=%d model=%d", effects.Load(), asked, dispatches, m.calls)
	}
}
