package hosttools

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/guard"
	"github.com/omengye/deerflow-acp/go-harness/internal/mcp"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/toolutils"
)

type discoveryContext struct {
	agent.ContextMock
	invocation string
	state      session.State
}

func (c *discoveryContext) State() session.State                 { return c.state }
func (c *discoveryContext) ReadonlyState() session.ReadonlyState { return c.state }
func (c *discoveryContext) InvocationID() string                 { return c.invocation }

func TestMCPDiscoveryAfterConfirmation(t *testing.T) {
	ctx := t.Context()
	srv := sdk.NewServer(&sdk.Implementation{Name: "fixture", Version: "1"}, nil)
	for i := range 12 {
		sdk.AddTool(srv, &sdk.Tool{Name: fmt.Sprintf("probe%d", i)}, func(context.Context, *sdk.CallToolRequest, struct{}) (*sdk.CallToolResult, any, error) {
			t.Error("discovery executed an external tool")
			return nil, nil, nil
		})
	}
	endpoint := httptest.NewServer(sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return srv }, &sdk.StreamableHTTPOptions{JSONResponse: true}))
	t.Cleanup(endpoint.Close)
	url := endpoint.URL + "/mcp"
	manager, err := mcp.New(harness.MCPPolicy{AllowedURLPrefixes: []string{url}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	workspace := t.TempDir()
	bind := func(id string) Config {
		t.Helper()
		if err := manager.Bind(ctx, "owner", id, workspace, []harness.MCPServer{{Name: "fixture", Transport: "http", URL: url}}); err != nil {
			t.Fatal(err)
		}
		_, origin, lease, err := manager.AcquireForTurn(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = lease.Close() })
		return Config{MCP: lease, MCPOrigin: origin, PermissionMode: harness.PermissionModeAuto}
	}
	cfg := bind("first")
	s, err := New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	ss, err := session.InMemoryService().Create(ctx, &session.CreateRequest{AppName: "app", UserID: "user", SessionID: "session"})
	if err != nil {
		t.Fatal(err)
	}
	native := &discoveryContext{invocation: "original", state: ss.Session.State()}
	// ADK enumerates before it dispatches the approved search. Its toolset
	// hook must then update both the model declaration and executable map.
	before, err := s.remote.Tools(native)
	if err != nil || len(before) != 1 || before[0].Name() != "tool_search" {
		t.Fatalf("initial catalog %v: %v", before, err)
	}
	search := harness.PermissionRequest{ToolName: "tool_search", Arguments: []byte(`{"query":"probe4"}`)}
	reply, err := s.remote.search(ctx, search, native)
	if err != nil {
		t.Fatal(err)
	}
	matches := reply["matches"].([]string)
	if len(matches) != 1 {
		t.Fatal(matches)
	}
	name := matches[0]
	req := &model.LLMRequest{}
	if err = toolutils.PackTool(req, before[0].(toolutils.Tool)); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.remote.ProcessRequest(native, req); err != nil {
			t.Fatal(err)
		}
	}
	if len(req.Tools) != 2 || req.Tools[name] == nil || len(req.Config.Tools[0].FunctionDeclarations) != 2 || req.Config.Tools[0].FunctionDeclarations[1].Name != name {
		t.Fatalf("search lost or duplicated a declaration: %v", req.Tools)
	}
	src, err := s.Source(native, name)
	def, defErr := guard.Definition(req.Tools[name].(tool.Tool))
	if err != nil || defErr != nil || src.Definition != def || src.Binding != cfg.MCPOrigin || src.Original != "probe4" {
		t.Fatalf("source mismatch %+v: %v %v", src, err, defErr)
	}
	// A second search must not overwrite another adapter with the same name.
	req.Tools[name] = before[0]
	if _, err := s.remote.search(ctx, search, native); err != nil {
		t.Fatal(err)
	}
	if err := s.remote.ProcessRequest(native, req); !errors.Is(err, harness.ErrResourcesIncompatible) {
		t.Fatalf("adapter collision: %v", err)
	}
	// The SDK may reuse a Toolset. Neither cached adapters nor a source
	// lookup during confirmation should expose a previous turn's tools.
	native.invocation = "new-invocation"
	if _, err := s.Source(native, name); err != nil {
		t.Fatal(err)
	}
	if items, err := s.remote.Tools(native); err != nil || len(items) != 1 || items[0].Name() != "tool_search" {
		t.Fatalf("selection escaped invocation: %v %v", items, err)
	}
	reopen := func(c Config, invocation string, want int) {
		t.Helper()
		native.invocation = invocation
		next, err := New(ctx, c)
		if err != nil {
			t.Fatal(err)
		}
		items, err := next.remote.Tools(native)
		if err != nil || len(items) != want || items[len(items)-1].Name() != "tool_search" || want == 2 && items[0].Name() != name {
			t.Fatalf("reopened %s: %v %v", invocation, items, err)
		}
	}
	reopen(cfg, "original", 2)
	reopen(cfg, "new-invocation", 1)
	reopen(bind("replacement"), "original", 1)
	cfg.Policy.Denylist = []string{name}
	reopen(cfg, "original", 1)
}
