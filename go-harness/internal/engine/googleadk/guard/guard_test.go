package guard

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/adk/v2/tool/toolconfirmation"
)

type receipts []harness.ToolReceipt

func (r receipts) ListToolReceipts(context.Context, string) ([]harness.ToolReceipt, error) {
	return r, nil
}

func TestOnlyExactPendingReceiptCanResume(t *testing.T) {
	p := harness.PermissionRequest{SessionID: "s", RunID: "r", ConfigVersion: 2, ToolName: "write", ToolCallID: "call", Arguments: []byte(`{"value":1}`)}
	r := harness.ToolReceipt{SessionID: "s", RunID: "r", ConfigVersion: 2, ToolName: "write", ToolCallID: "call", ArgumentsDigest: digest(p.Arguments), State: harness.ReceiptPending}
	if err := requirePending(receipts{r}, p); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*harness.PermissionRequest){
		func(x *harness.PermissionRequest) { x.SessionID = "other" },
		func(x *harness.PermissionRequest) { x.RunID = "other" },
		func(x *harness.PermissionRequest) { x.ConfigVersion++ },
		func(x *harness.PermissionRequest) { x.ToolName = "other" },
		func(x *harness.PermissionRequest) { x.ToolCallID = "other" },
		func(x *harness.PermissionRequest) { x.Arguments = []byte(`{"value":2}`) },
	} {
		changed := p
		mutate(&changed)
		if err := requirePending(receipts{r}, changed); !errors.Is(err, harness.ErrReceiptConflict) {
			t.Errorf("changed call was not rejected: %v", err)
		}
	}
	for _, state := range []harness.ReceiptState{harness.ReceiptCompleted, harness.ReceiptFailed, harness.ReceiptNotExecuted, harness.ReceiptNoEffect, harness.ReceiptStarted, harness.ReceiptUncertain} {
		r.State = state
		want := harness.ErrReceiptConflict
		if state == harness.ReceiptStarted || state == harness.ReceiptUncertain {
			want = harness.ErrReconciliationRequired
		}
		if err := requirePending(receipts{r}, p); !errors.Is(err, want) {
			t.Errorf("receipt %s: %v, want %v", state, err, want)
		}
	}
}

type toolContext struct {
	agent.ContextMock
	approval *toolconfirmation.ToolConfirmation
}

func (*toolContext) AppName() string                                        { return "app" }
func (*toolContext) Done() <-chan struct{}                                  { return nil }
func (*toolContext) Deadline() (time.Time, bool)                            { return time.Time{}, false }
func (*toolContext) UserID() string                                         { return "user" }
func (*toolContext) SessionID() string                                      { return "session" }
func (*toolContext) AgentName() string                                      { return "worker" }
func (*toolContext) InvocationID() string                                   { return "invocation" }
func (*toolContext) FunctionCallID() string                                 { return "call" }
func (c *toolContext) ToolConfirmation() *toolconfirmation.ToolConfirmation { return c.approval }

func testConfig() Config {
	return Config{AppName: "app", UserID: "user", SessionID: "session", RunID: "run", Receipts: receipts{},
		Authorize: func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
			return harness.AllowOnce, nil
		},
		Emit: func(context.Context, harness.RunEvent) error { return nil },
	}
}

func testTool(t *testing.T) tool.Tool {
	t.Helper()
	fn, err := functiontool.New(functiontool.Config{Name: "write"}, func(agent.Context, struct{}) (map[string]string, error) {
		return nil, errors.New("unexpected dispatch")
	})
	if err != nil {
		t.Fatal(err)
	}
	return fn
}

func TestCanceledNodeStopsBeforeModelAndToolDispatch(t *testing.T) {
	// ADK can release an event producer at the same time it cancels the
	// node after an append failure. Exercise the callback that wakes up.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	node := &agent.StrictContextMock{Ctx: ctx}
	for _, stage := range []string{"model", "tool"} {
		t.Run(stage, func(t *testing.T) {
			g, err := New(testConfig())
			if err != nil {
				t.Fatal(err)
			}
			if stage == "model" {
				_, err = g.beforeModel(node, &model.LLMRequest{})
			} else {
				_, err = g.beforeTool(node, testTool(t), nil)
			}
			if !errors.Is(err, context.Canceled) || !errors.Is(g.Err(), context.Canceled) {
				t.Fatalf("callback error = %v, guard error = %v", err, g.Err())
			}
		})
	}
}

func TestSourceChangeBeforeFirstDispatch(t *testing.T) {
	ctx := &toolContext{}
	fn := testTool(t)
	def, err := Definition(fn)
	if err != nil {
		t.Fatal(err)
	}
	src := Source{Server: "mcp", Original: "write", Binding: "a", Generation: "client-1", Definition: def}
	cfg := testConfig()
	cfg.Source = func(agent.ReadonlyContext, string) (Source, error) { return src, nil }
	cfg.Emit = func(context.Context, harness.RunEvent) error {
		t.Fatal("source drift reached receipt writer")
		return nil
	}
	g, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = g.beforeModel(ctx, &model.LLMRequest{Tools: map[string]any{"write": fn}}); err != nil {
		t.Fatal(err)
	}
	src.Generation = "client-2"
	if _, err = g.beforeTool(ctx, fn, nil); !errors.Is(err, harness.ErrResourcesWaiting) {
		t.Fatalf("wrong error: %v", err)
	}
}

func TestMCPApprovalRequiresStableConnectionOrAuthorizedRebind(t *testing.T) {
	src := Source{Server: "local", Original: "write", Binding: "b1", RestoreOrigin: "b1", Definition: "def", Generation: "program"}
	o := offer{"def", sourceKey(src)}
	src.Connection = "c1"
	if !o.accepts("def", src) {
		t.Fatal("idle catalog cannot acquire its first connection")
	}
	saved := pending{Source: sourceKey(src), Restore: recoveryKey(src), Binding: digest([]byte(src.Binding))}
	o.source = sourceKey(src)
	src.Connection = "c2"
	if saved.matches(src) || o.accepts("def", src) {
		t.Fatal("accepted a replacement in the same binding")
	}
	src.Binding = "b2"
	if !saved.matches(src) {
		t.Fatal("rejected authorized recipe restoration")
	}
	for _, change := range []func(*Source){
		func(s *Source) { s.RestoreOrigin = "" },
		func(s *Source) { s.RestoreOrigin = "other" },
		func(s *Source) { s.Definition = "other" },
		func(s *Source) { s.Generation = "other" },
		func(s *Source) { s.Original = "other" },
	} {
		other := src
		change(&other)
		if saved.matches(other) {
			t.Fatalf("unrelated source inherited approval: %#v", other)
		}
	}
}

type confirmationContext struct {
	toolContext
	branch, invocation string
}

func (c *confirmationContext) Branch() string       { return c.branch }
func (c *confirmationContext) InvocationID() string { return c.invocation }

func TestConfirmationVisibilityIsEphemeral(t *testing.T) {
	ctx := &confirmationContext{branch: "parent", invocation: "first"}
	src := Source{Server: "local", Original: "write", Binding: "b1", Connection: "c1", Definition: "def"}
	g, err := New(testConfig())
	if err != nil {
		t.Fatal(err)
	}
	g.grants.Store("caller", pending{visible: confirmationScope(ctx, "write", src)})
	if !g.Confirming(ctx, "write", src) {
		t.Fatal("validated tool missing")
	}
	other := src
	other.Connection = "c2"
	if g.Confirming(ctx, "write", other) || g.Confirming(ctx, "alias", src) ||
		g.Confirming(&confirmationContext{branch: "sibling", invocation: "first"}, "write", src) ||
		g.Confirming(&confirmationContext{branch: "parent", invocation: "next"}, "write", src) {
		t.Fatal("confirmation escaped its validated source or scope")
	}
	g.grants.Delete("caller")
	if g.Confirming(ctx, "write", src) {
		t.Fatal("consumed confirmation still visible")
	}
}

func TestApprovalCannotOverrideHostOrMigrateAcrossRoles(t *testing.T) {
	ctx := &toolContext{approval: &toolconfirmation.ToolConfirmation{Confirmed: true}}
	fn := testTool(t)
	def, err := Definition(fn)
	if err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []string{"missing_grant", "role_changed", "revoked", "duplicate"} {
		t.Run(scenario, func(t *testing.T) {
			cfg := testConfig()
			var events []string
			cfg.Emit = func(_ context.Context, e harness.RunEvent) error { events = append(events, e.Kind); return nil }
			if scenario == "revoked" {
				cfg.Authorize = func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
					return harness.RejectOnce, nil
				}
			}
			g, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			c, err := g.call(ctx, "call", "write", nil)
			if err != nil {
				t.Fatal(err)
			}
			if scenario != "missing_grant" {
				g.grants.Store(c.identity, pending{Definition: def, Source: sourceKey(Source{}), Approved: true})
			}
			if scenario == "role_changed" {
				g.cfg.RoleID = "other"
			}
			if scenario == "duplicate" {
				if _, err := g.beforeTool(ctx, fn, nil); err != nil {
					t.Fatal(err)
				}
				if _, err := g.afterTool(ctx, fn, nil, nil, nil); err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(events, []string{"tool_execute", "tool_end"}) {
					t.Fatal(events)
				}
				events = nil
			}
			if _, err := g.beforeTool(ctx, fn, nil); !errors.Is(err, harness.ErrPermissionDenied) || len(events) != 0 {
				t.Fatalf("wrong dispatch: %v events=%v", err, events)
			}
		})
	}
}

func TestFailedReceiptClaimStopsModelLoop(t *testing.T) {
	ctx := &toolContext{}
	fn := testTool(t)
	cfg := testConfig()
	var events []string
	cfg.Emit = func(_ context.Context, e harness.RunEvent) error {
		events = append(events, e.Kind)
		if e.Kind == "tool_execute" {
			return harness.ErrReceiptConflict
		}
		return nil
	}
	g, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.beforeModel(ctx, &model.LLMRequest{Tools: map[string]any{"write": fn}}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.beforeTool(ctx, fn, nil); !errors.Is(err, harness.ErrReceiptConflict) {
		t.Fatal(err)
	}
	_, _ = g.afterTool(ctx, fn, nil, nil, harness.ErrReceiptConflict)
	if _, err := g.beforeModel(ctx, &model.LLMRequest{}); !errors.Is(err, harness.ErrReceiptConflict) {
		t.Fatal(err)
	}
	if !slices.Equal(events, []string{"tool_start", "tool_execute"}) {
		t.Fatalf("incorrect receipt events: %v", events)
	}
}
