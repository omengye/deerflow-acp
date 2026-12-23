package eino

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cloudwego/eino/schema"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	durablebudget "github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/mcp"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
)

// Execute a and c, suspend b, then reconstruct the engine and SQLite store.
// Only the original MCP binding can finish the authorized call.
func TestMCPParallelBatchReopen(t *testing.T) {
	for _, replace := range []bool{false, true} {
		t.Run(fmt.Sprintf("replace=%t", replace), func(t *testing.T) {
			ctx := t.Context()
			var effects [3]atomic.Int32
			serve := func() string {
				s := sdk.NewServer(&sdk.Implementation{Name: "test", Version: "1"}, nil)
				for i, name := range []string{"a", "b", "c"} {
					sdk.AddTool(s, &sdk.Tool{Name: name, Description: "record " + name}, func(context.Context, *sdk.CallToolRequest, struct{}) (*sdk.CallToolResult, any, error) {
						effects[i].Add(1)
						return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "receipt-" + name}}}, nil, nil
					})
				}
				h := httptest.NewServer(sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return s }, nil))
				t.Cleanup(h.Close)
				return h.URL
			}
			m, err := mcp.New(harness.MCPPolicy{AllowHTTP: true})
			if err != nil {
				t.Fatal(err)
			}
			defer m.Close()
			cwd := t.TempDir()
			f := &parallelPermissionFixture{limits: harness.BudgetLimits{MaxModelCalls: 2, MaxToolCalls: 3, MaxTokens: 100000}, broker: &fixtureInteractionBroker{decisions: make(map[string]harness.PermissionDecision)}}
			f.store, f.ledger, f.req, f.scope = durableFixture(t, "mcp-reopen", f.limits)
			f.req.Session.CWD = cwd
			bind := func() {
				t.Helper()
				if err := m.Bind(ctx, "owner", f.req.Session.ID, cwd, []harness.MCPServer{{Name: "fixture", Transport: "http", URL: serve()}}); err != nil {
					t.Fatal(err)
				}
			}
			bind()
			f.hooks = ExecutionHooks{Broker: f.broker, StageCheckpoint: func(_ context.Context, s StagedExecutionCheckpoint) error { f.staged = s; return nil }}
			connect := func(model *scriptedModel) (*Engine, *mcp.Lease) {
				t.Helper()
				_, _, lease, err := m.AcquireForTurn(ctx, f.req.Session.ID)
				if err != nil {
					t.Fatal(err)
				}
				e := newTestEngine(t, Config{Model: "fixture", ChatModel: model, MaxIterations: 3, SessionStore: f.store, CheckpointStore: f.store, Budget: f.limits, BudgetLedger: f.ledger,
					PermissionMode: harness.PermissionModeFullAccess, PermissionRules: harness.PermissionRuleSet{{Tool: "mcp:fixture/b", Action: harness.PermissionActionAsk}},
					ExtensionFactory: func(context.Context, harness.RunRequest, json.RawMessage) (RunExtensions, error) {
						return RunExtensions{MCP: lease, MCPExposure: "auto"}, nil
					}})
				return e, lease
			}
			planner := &scriptedModel{}
			planner.stream = func(_ context.Context, step int, _ []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
				if step != 0 {
					return nil, errors.New("model called before approval")
				}
				planner.mu.Lock()
				defer planner.mu.Unlock()
				if len(planner.tools) == 0 {
					return nil, errors.New("no tool catalog offered to model")
				}
				names := planner.tools[len(planner.tools)-1]
				var calls []schema.ToolCall
				for _, id := range []string{"a", "b", "c"} {
					idx := slices.IndexFunc(names, func(n string) bool { return strings.HasPrefix(n, "mcp_fixture_"+id+"_") })
					if idx < 0 {
						return nil, fmt.Errorf("missing %s in %v", id, names)
					}
					calls = append(calls, schema.ToolCall{ID: id, Type: "function", Function: schema.FunctionCall{Name: names[idx], Arguments: "{}"}})
				}
				return schema.StreamReaderFromArray([]*schema.Message{schema.AssistantMessage("", calls)}), nil
			}
			first, lease := connect(planner)
			runCtx := func() context.Context { return WithExecutionHooks(durablebudget.WithScope(ctx, f.scope), f.hooks) }
			result, err := first.Run(runCtx(), f.req, f.emit, nil)
			lease.Close()
			counts := func() [3]int32 { return [3]int32{effects[0].Load(), effects[1].Load(), effects[2].Load()} }
			if err != nil || result.StopReason != "waiting_input" || len(f.staged.Interrupts) != 1 || counts() != [3]int32{1, 0, 1} {
				t.Fatalf("pause: stop=%s effects=%v pending=%d err=%v", result.StopReason, counts(), len(f.staged.Interrupts), err)
			}
			if p := f.broker.requests[f.staged.Interrupts[0].IntentID]; p.MCPServer != "fixture" || p.MCPTool != "b" {
				t.Fatalf("wrong authorization: %s/%s", p.MCPServer, p.MCPTool)
			}
			if err = f.store.Set(ctx, f.staged.ID, f.staged.Data); err != nil {
				t.Fatal(err)
			}
			if err = f.ledger.EndAttempt(ctx, f.scope, durablebudget.OutcomeWaitingInput); err != nil {
				t.Fatal(err)
			}
			var path string
			if err = f.store.DB().QueryRow("SELECT file FROM pragma_database_list WHERE name='main'").Scan(&path); err != nil {
				t.Fatal(err)
			}
			if err = f.store.Close(); err != nil {
				t.Fatal(err)
			}
			f.store, err = sqlite.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer f.store.Close()
			f.ledger, err = durablebudget.New(f.store.DB(), durablebudget.Config{})
			if err != nil {
				t.Fatal(err)
			}
			if replace {
				if err = m.Release(ctx, "owner", f.req.Session.ID); err != nil {
					t.Fatal(err)
				}
				bind()
			}
			finish := &scriptedModel{stream: func(_ context.Context, _ int, input []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
				var ids []string
				for _, msg := range input {
					if msg.Role == schema.Tool {
						raw, err := json.Marshal(msg)
						if err != nil || !strings.Contains(string(raw), "receipt-"+msg.ToolCallID) {
							return nil, fmt.Errorf("missing receipt for %s", msg.ToolCallID)
						}
						ids = append(ids, msg.ToolCallID)
					}
				}
				if !slices.Equal(ids, []string{"a", "b", "c"}) {
					return nil, fmt.Errorf("lost tool order: %v", ids)
				}
				return textStream("done"), nil
			}}
			resumed, next := connect(finish)
			defer next.Close()
			f.approveAll(t)
			result, err = resumed.Resume(runCtx(), f.req, f.staged.ID, f.emit, nil)
			if replace {
				if !errors.Is(err, harness.ErrResourcesWaiting) || counts() != [3]int32{1, 0, 1} || finish.calls != 0 || f.staged.Remove {
					t.Fatalf("changed source: effects=%v model=%d err=%v", counts(), finish.calls, err)
				}
				return
			}
			if err != nil || result.StopReason != "end_turn" || !f.staged.Remove || counts() != [3]int32{1, 1, 1} || finish.calls != 1 {
				t.Fatalf("resume: stop=%s effects=%v model=%d err=%v", result.StopReason, counts(), finish.calls, err)
			}
			snap, err := f.ledger.Snapshot(ctx, f.scope.RootBudgetID)
			if err != nil || snap.ModelCalls != 2 || snap.ToolCalls != 3 || snap.HeldTokens != 0 {
				t.Fatalf("charges: %+v %v", snap, err)
			}
		})
	}
}
