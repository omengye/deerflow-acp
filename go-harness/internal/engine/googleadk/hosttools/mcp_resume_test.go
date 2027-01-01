package hosttools

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"iter"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/guard"
	"github.com/omengye/deerflow-acp/go-harness/internal/mcp"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/plugin"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/toolconfirmation"
	"google.golang.org/genai"
)

type resumeCatalogModel struct {
	script
	offers, declarations [][]string
}

func (m *resumeCatalogModel) GenerateContent(ctx context.Context, req *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	m.offers = append(m.offers, slices.Sorted(maps.Keys(req.Tools)))
	var names []string
	if req.Config != nil {
		for _, group := range req.Config.Tools {
			for _, decl := range group.FunctionDeclarations {
				names = append(names, decl.Name)
			}
		}
	}
	slices.Sort(names)
	m.declarations = append(m.declarations, names)
	return m.script.GenerateContent(ctx, req, stream)
}

// A search selects several tools, but a single approval cannot restore that
// selection on a new connection. Even an identical recipe needs its explicit
// restore grant. Exercise the ADK confirmation processor with a new Runner.
func TestMCPSearchResumeHostRecipe(t *testing.T) {
	ctx := t.Context()
	var effects [12]atomic.Int32
	server := sdk.NewServer(&sdk.Implementation{Name: "fixture", Version: "1"}, nil)
	for i := range effects {
		name := fmt.Sprintf("probe%d", i)
		sdk.AddTool(server, &sdk.Tool{Name: name}, func(context.Context, *sdk.CallToolRequest, struct{}) (*sdk.CallToolResult, any, error) {
			effects[i].Add(1)
			return nil, map[string]bool{"done": true}, nil
		})
	}
	endpoint := httptest.NewServer(sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return server }, &sdk.StreamableHTTPOptions{JSONResponse: true}))
	defer endpoint.Close()
	workspace := t.TempDir()
	svc := session.InMemoryService()
	if _, err := svc.Create(ctx, &session.CreateRequest{AppName: "app", UserID: "user", SessionID: "session"}); err != nil {
		t.Fatal(err)
	}
	ref := harness.MCPResourceRef{Version: 2, SessionID: "session", HostRecipeID: "fixture-recipe"}
	var target, confirmation string
	var pending receipts
	m := &resumeCatalogModel{}
	authorizations, dispatches := 0, 0

	// Re-create the manager as well as the Runner. The saved descriptor
	// remains fixed while each new manager allocates a different generation.
	run := func(phase string) error {
		t.Helper()
		manager, err := mcp.New(harness.MCPPolicy{})
		if err != nil {
			t.Fatal(err)
		}
		defer manager.Close()
		recipe := harness.HostMCPRecipe{ID: ref.HostRecipeID, Workspace: workspace, RestoreOnRestart: phase != "manual", Servers: []harness.MCPServer{{Name: "fixture", Transport: "http", URL: endpoint.URL + "/mcp"}}}
		if err = manager.ConfigureHostRecipes([]harness.HostMCPRecipe{recipe}); err != nil {
			t.Fatal(err)
		}
		var lease *mcp.Lease
		if phase == "start" {
			if err = manager.Bind(ctx, "owner", "session", workspace, nil); err != nil {
				t.Fatal(err)
			}
			ref.Descriptor, ref.OriginGeneration, lease, err = manager.AcquireForTurn(ctx, "session")
		} else {
			var generation string
			if phase == "manual" {
				if err = manager.Bind(ctx, "owner", "session", workspace, nil); err != nil {
					t.Fatal(err)
				}
				generation, err = manager.Generation(ctx, "session")
			} else {
				generation, err = manager.RestoreHost(ctx, ref, workspace)
			}
			if err != nil || generation == "" || generation == ref.OriginGeneration {
				t.Fatalf("expected a new binding: %v", err)
			}
			lease, err = manager.Acquire(ctx, "session", ref.Descriptor, generation)
		}
		if err != nil || lease == nil {
			t.Fatalf("acquire: %v", err)
		}
		defer lease.Close()
		catalog := lease.Catalog()
		if len(catalog) != 1 || len(catalog[0].Tools) != len(effects) {
			t.Fatal("missing fixture catalog")
		}
		cards := catalog[0].Tools
		idx := slices.IndexFunc(cards, func(c mcp.CatalogTool) bool { return c.Original == "probe1" })
		if idx < 0 {
			t.Fatal("missing fixture tool")
		}
		if target != "" && target != cards[idx].Name {
			t.Fatal("tool identity drift")
		}
		target = cards[idx].Name
		req := harness.RunRequest{RunID: "run", Session: harness.Session{ID: "session", CWD: workspace}}
		s, err := New(ctx, Config{Request: req, MCP: lease, MCPOrigin: ref.OriginGeneration, MCPHostRestore: manager.HostRecipeStatus(ref) == "restorable", PermissionMode: harness.PermissionModeAsk,
			Permission: func(_ context.Context, p harness.PermissionRequest) (harness.PermissionDecision, error) {
				if p.TrustedBuiltin && p.ToolName == "tool_search" && phase == "start" {
					return harness.AllowOnce, nil
				}
				if p.ToolName != target || p.MCPServer != "fixture" || p.MCPTool != "probe1" || p.ToolCallID != "call" {
					return "", harness.ErrPermissionDenied
				}
				authorizations++
				if phase == "start" {
					return "", tool.ErrConfirmationRequired
				}
				return harness.AllowOnce, nil
			}})
		if err != nil {
			t.Fatal(err)
		}
		g, err := guard.New(guard.Config{AppName: "app", UserID: "user", RunID: "run", SessionID: "session", Sessions: svc, Receipts: pending, Prepare: s.Prepare, Source: s.Source, Authorize: s.Authorize,
			Emit: func(_ context.Context, e harness.RunEvent) error {
				if e.ToolName == target {
					switch e.Kind {
					case "tool_start":
						pending = append(pending, harness.ToolReceipt{SessionID: e.SessionID, RunID: e.RunID, ToolCallID: e.ToolCallID, ToolName: e.ToolName, ArgumentsDigest: fmt.Sprintf("%x", sha256.Sum256(e.Arguments)), State: harness.ReceiptPending})
					case "tool_execute":
						dispatches++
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
		rc := runner.Config{AppName: "app", Agent: a, SessionService: svc}
		rc.PluginConfig.Plugins = []*plugin.Plugin{g.Plugin()}
		r, err := runner.New(rc)
		if err != nil {
			t.Fatal(err)
		}
		msg := genai.NewContentFromText("start", genai.RoleUser)
		if phase == "start" {
			m.rounds = [][]*genai.Part{{callPart("search", "tool_search", map[string]any{"query": "probe1"})}, {callPart("call", target, map[string]any{})}}
		} else {
			msg.Parts = []*genai.Part{{FunctionResponse: &genai.FunctionResponse{Name: toolconfirmation.FunctionCallName, ID: confirmation, Response: map[string]any{"confirmed": true}}}}
		}
		for event, err := range r.Run(ctx, "user", "session", msg, agent.RunConfig{}) {
			if err != nil {
				return errors.Join(g.Err(), err)
			}
			for fc := range event.FunctionCalls() {
				if fc.Name == toolconfirmation.FunctionCallName {
					orig, err := toolconfirmation.OriginalCallFrom(fc)
					if err != nil || orig == nil || orig.Name != target || confirmation != "" {
						t.Fatal("unexpected confirmation")
					}
					confirmation = fc.ID
				}
			}
		}
		if err = g.Err(); err != nil {
			return err
		}
		if phase == "restore" {
			for _, err := range r.Run(ctx, "user", "session", genai.NewContentFromText("next", genai.RoleUser), agent.RunConfig{}) {
				if err != nil {
					return err
				}
			}
		}
		return g.Err()
	}
	if err := run("start"); err != nil {
		t.Fatal(err)
	}
	if confirmation == "" || len(pending) != 1 || authorizations != 1 || dispatches != 0 || len(m.offers) != 2 || !slices.Equal(m.offers[0], []string{"tool_search"}) || len(m.offers[1]) < 3 || !slices.Contains(m.offers[1], target) {
		t.Fatalf("missing search or pending approval: %v approvals=%d dispatches=%d", m.offers, authorizations, dispatches)
	}
	if err := run("manual"); !errors.Is(err, harness.ErrResourcesWaiting) || len(m.offers) != 2 || dispatches != 0 || authorizations != 1 {
		t.Fatalf("untrusted generation inherited the request: %v offers=%v", err, m.offers)
	}
	if err := run("restore"); err != nil {
		t.Fatal(err)
	}
	if dispatches != 1 || authorizations != 3 || len(m.offers) != 4 || !slices.Equal(m.offers[3], []string{"tool_search"}) {
		t.Fatalf("restore: dispatches=%d authorizations=%d offers=%v", dispatches, authorizations, m.offers)
	}
	if !slices.Equal(m.offers[2], []string{"tool_search"}) {
		t.Fatalf("approval changed the model catalog after dispatch: %v", m.offers[2])
	}
	for i, names := range m.declarations {
		if !slices.Equal(names, m.offers[i]) {
			t.Fatalf("model step %d: declarations=%v dispatch=%v", i, names, m.offers[i])
		}
	}
	for i := range effects {
		if got := effects[i].Load(); i == 1 && got != 1 || i != 1 && got != 0 {
			t.Fatalf("probe%d executed %d times", i, got)
		}
	}
}
