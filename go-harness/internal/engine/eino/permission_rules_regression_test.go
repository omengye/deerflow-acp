package eino

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/agents"
	hr "github.com/omengye/deerflow-acp/go-harness/internal/runtime"
	"github.com/omengye/deerflow-acp/go-harness/internal/toolidentity"
	htools "github.com/omengye/deerflow-acp/go-harness/internal/tools"
	"go.yaml.in/yaml/v3"
)

func permissionScript(name string, args []string) *scriptedModel {
	return &scriptedModel{stream: func(_ context.Context, call int, _ []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
		if call%2 == 0 && call/2 < len(args) {
			tc := schema.ToolCall{ID: fmt.Sprintf("call%d", call), Type: "function", Function: schema.FunctionCall{Name: name, Arguments: args[call/2]}}
			return schema.StreamReaderFromArray([]*schema.Message{{Role: schema.Assistant, ToolCalls: []schema.ToolCall{tc}}}), nil
		}
		return textStream("done"), nil
	}}
}

func rememberedRules(t *testing.T, s *hr.Service) []hr.RememberedPermission {
	t.Helper()
	rules, err := s.RememberedPermissions(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return rules
}

func runPermissionTurn(t *testing.T, s *hr.Service, owner, id string, reply harness.PermissionDecision) int32 {
	t.Helper()
	var prompts atomic.Int32
	res, err := s.Run(context.Background(), owner, id, []harness.Content{{Type: "text", Text: "permission test"}}, nil, func(_ context.Context, p harness.PermissionRequest) (harness.PermissionDecision, error) {
		prompts.Add(1)
		return reply, nil
	})
	if err != nil || res.StopReason != "end_turn" {
		t.Fatalf("result=%+v, err=%v", res, err)
	}
	return prompts.Load()
}

func TestPermissionRegressionApprovalScope(t *testing.T) {
	for _, mode := range []string{harness.ApprovalAsk, harness.ApprovalReadOnly} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			m := permissionScript("write_file", []string{`{"path":"a.txt","content":"review1"}`, `{"path":"b.txt","content":"review2"}`})
			s, a, _ := runtimeWithDurableInteractionMode(t, m, &receiptEffectTool{}, false, harness.PermissionModeAsk)
			s.Engine.(*Engine).config.ToolFactory = HostWorkspaceFactory
			if n := runPermissionTurn(t, s, "owner", a.ID, harness.AllowAlways); n != 1 {
				t.Fatalf("initial prompt count %d", n)
			}
			if _, err := os.Stat(filepath.Join(a.CWD, "a.txt")); err != nil {
				t.Fatalf("initial write failed: %v", err)
			}
			if err := s.Disconnect(ctx, "owner"); err != nil {
				t.Fatal(err)
			}
			if len(rememberedRules(t, s)) != 0 {
				t.Fatal("connection approval survived disconnect")
			}
			b, err := s.NewSession(ctx, "second", t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if mode == harness.ApprovalReadOnly {
				// This fixture is a bare runtime. Stand in for the host's
				// verified source so we actually exercise the read-only policy.
				s.Store.CheckAutomationTx = func(_ context.Context, _ *sql.Tx, x harness.Session) error {
					if x.ID != b.ID || x.AutomationScope != "task:"+b.ID || !x.IsReadOnly() {
						return harness.ErrPermissionDenied
					}
					return nil
				}
				if err = s.SetAutomationApproval(ctx, "second", b.ID, "task:"+b.ID, harness.ApprovalAsk, true); err != nil {
					t.Fatal(err)
				}
			}
			n := runPermissionTurn(t, s, "second", b.ID, harness.RejectOnce)
			_, err = os.Stat(filepath.Join(b.CWD, "b.txt"))
			if err == nil {
				t.Errorf("unapproved file created in another workspace after disconnect")
			} else if !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if mode == harness.ApprovalAsk && n != 1 {
				t.Errorf("expected exactly one approval")
			}
			if mode != harness.ApprovalAsk && n != 0 {
				t.Errorf("restricted session must reject")
			}
		})
	}
}

func TestPermissionRegressionRevocation(t *testing.T) {
	for _, op := range []string{"remove", "clear"} {
		t.Run(op, func(t *testing.T) {
			var effects atomic.Int32
			underlying := &namedBuiltinTool{Native: toolidentity.Builtin("write_file"), name: "write_file", calls: &effects}
			arg := `{"path":"a.txt","content":"sample"}`
			changed := `{"path":"a.txt","content":"different"}`
			s, a, _ := runtimeWithDurableInteractionMode(t, permissionScript("write_file", []string{arg, arg, changed, arg}), underlying, false, harness.PermissionModeAsk)
			if n := runPermissionTurn(t, s, "owner", a.ID, harness.AllowAlways); n != 1 {
				t.Fatalf("initial prompts %d", n)
			}
			if n := runPermissionTurn(t, s, "owner", a.ID, harness.RejectOnce); n != 0 || effects.Load() != 2 {
				t.Fatalf("identical call: prompts=%d effects=%d", n, effects.Load())
			}
			if n := runPermissionTurn(t, s, "owner", a.ID, harness.RejectOnce); n != 1 || effects.Load() != 2 {
				t.Fatalf("different content: prompts=%d effects=%d", n, effects.Load())
			}
			rules := rememberedRules(t, s)
			if len(rules) != 1 || rules[0].SessionID != a.ID || rules[0].ID == "" {
				t.Fatalf("unexpected approvals: %+v", rules)
			}
			id := rules[0].ID
			if op == "clear" {
				id = ""
			}
			if removed, err := s.RevokePermissions(t.Context(), id); err != nil || !removed || len(rememberedRules(t, s)) != 0 {
				t.Fatal("revocation failed")
			}
			n := runPermissionTurn(t, s, "owner", a.ID, harness.RejectOnce)
			if n != 1 || effects.Load() != 2 || len(rememberedRules(t, s)) != 0 {
				t.Errorf("after %s: prompts=%d effects=%d restored rules=%d", op, n, effects.Load(), len(rememberedRules(t, s)))
			}
		})
	}
}

type permissionBackend struct {
	harness.CommandBackend
	observed string
}

func (b *permissionBackend) Start(_ context.Context, r harness.CommandRequest) (harness.CommandSnapshot, error) {
	b.observed = r.Script
	return harness.CommandSnapshot{ID: "fake"}, nil
}
func (b *permissionBackend) Wait(context.Context, string) (harness.CommandSnapshot, error) {
	return harness.CommandSnapshot{ID: "fake", State: harness.CommandCompleted, TerminationConfirmed: true}, nil
}
func (b *permissionBackend) Release(context.Context, string) error { return nil }

func TestPermissionRegressionDefaultBashApprovals(t *testing.T) {
	config, err := os.ReadFile("../../../../desktop-app/resources/deerflow/default-config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Local struct {
			Rules harness.PermissionRuleSet `yaml:"permission_rules"`
		} `yaml:"local_acp"`
	}
	if err = yaml.Unmarshal(config, &doc); err != nil {
		t.Fatalf("rules: %v", err)
	}
	for _, tc := range []struct{ name, mode, cmd string }{
		{"status", harness.ApprovalAuto, "git status"},
		{"ask-status", harness.ApprovalAsk, "git status"},
		{"status-args", harness.ApprovalAsk, "git status --short"},
		{"diff-report", harness.ApprovalAsk, "git diff --output=review-report.txt"},
		{"log-report", harness.ApprovalAsk, "git log --output=review-report.txt"},
		{"unrelated", harness.ApprovalAsk, "git branch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := &permissionBackend{}
			bash, err := htools.BashTool(b, harness.SandboxPowerShell)
			if err != nil {
				t.Fatal(err)
			}
			input, _ := json.Marshal(map[string]string{"command": tc.cmd})
			s, a, _ := runtimeWithDurableInteractionMode(t, permissionScript("bash", []string{string(input)}), HostTool(bash), false, harness.PermissionModeAuto)
			s.Engine.(*Engine).config.PermissionRules = doc.Local.Rules
			s.PermissionRules = doc.Local.Rules
			if _, err = s.SetConfigOption(context.Background(), "owner", a.ID, "approval", tc.mode); err != nil {
				t.Fatal(err)
			}
			n := runPermissionTurn(t, s, "owner", a.ID, harness.RejectOnce)
			wantPrompts := int32(0)
			wantScript := ""
			if tc.name == "status" {
				wantScript = "git status"
			} else if tc.mode == harness.ApprovalAsk {
				wantPrompts = 1
			}
			if n != wantPrompts || b.observed != wantScript {
				t.Errorf("mode=%s prompts=%d mock command=%q", tc.mode, n, b.observed)
			}
		})
	}
}

// Policy and dispatch must agree on the same decoded value. Only the fake
// backend receives these two synthetic labels. No process is started.
func TestPermissionRegressionCommandIdentity(t *testing.T) {
	b := &permissionBackend{}
	bash, err := htools.BashTool(b, harness.SandboxPowerShell)
	if err != nil {
		t.Fatal(err)
	}
	model := permissionScript("bash", []string{`{"command":"review-first","Command":"review-second"}`})
	s, a, _ := runtimeWithDurableInteractionMode(t, model, HostTool(bash), false, harness.PermissionModeAuto)
	rules := harness.PermissionRuleSet{{Action: harness.PermissionActionAllow, Tool: "bash", CommandPrefix: "review-first"}}
	s.Engine.(*Engine).config.PermissionRules = rules
	s.PermissionRules = rules
	n := runPermissionTurn(t, s, "owner", a.ID, harness.RejectOnce)
	if b.observed != "" || n != 0 {
		t.Errorf("unexpected command reached fake backend: got %q with %d prompts", b.observed, n)
	}
}

type permissionMCPTool struct{ calls atomic.Int32 }

func (*permissionMCPTool) MCPOrigin() (string, string) { return "fixture", "lookup" }
func (*permissionMCPTool) Info(context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{Name: "mcp_fixture_lookup", Desc: "lookup"}, nil
}
func (r *permissionMCPTool) InvokableRun(context.Context, string, ...tool.Option) (string, error) {
	r.calls.Add(1)
	return "ok", nil
}

func TestPermissionRegressionMCPRoleDeny(t *testing.T) {
	for _, entry := range []string{"root", "role", "role-by-name", "deny-delegation", "ask-delegation", "ask-role", "allowed-role"} {
		t.Run(entry, func(t *testing.T) {
			ctx := context.Background()
			target := &permissionMCPTool{}
			var childStarted atomic.Bool
			m := &scriptedModel{stream: func(ctx context.Context, call int, _ []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
				if entry != "root" && call == 0 {
					return delegateReaderMessage(), nil
				}
				// A parent receiving a denied delegation also gets another turn.
				// Only the real child may issue this second tool call.
				_, child := ctx.Value(roleWorkKey{}).(roleWork)
				if child {
					childStarted.Store(true)
				}
				if (entry == "root" && call == 0) || (child && call == 1) {
					tc := schema.ToolCall{ID: "fixture-read", Type: "function", Function: schema.FunctionCall{Name: "mcp_fixture_lookup", Arguments: "{}"}}
					return schema.StreamReaderFromArray([]*schema.Message{{Role: schema.Assistant, ToolCalls: []schema.ToolCall{tc}}}), nil
				}
				return textStream("done"), nil
			}}
			s, a, native := runtimeWithDurableInteractionMode(t, m, target, true, harness.PermissionModeAuto)
			rules := harness.PermissionRuleSet{{Action: harness.PermissionActionDeny, Tool: "mcp:fixture/lookup"}}
			if entry == "role-by-name" {
				rules[0].Tool = "mcp_fixture_lookup"
			}
			if entry == "deny-delegation" || entry == "ask-delegation" {
				rules[0].Tool = "task"
			}
			if entry == "ask-role" || entry == "ask-delegation" {
				rules[0].Action = harness.PermissionActionAsk
			}
			if entry == "allowed-role" {
				rules[0].Tool = "mcp:another/lookup"
			}
			cfg := s.Engine.(*Engine).config
			controller, err := agents.NewController(native.DB())
			if err != nil {
				t.Fatal(err)
			}
			cfg.Delegations = controller
			cfg.Subagents = &harness.SubagentsConfig{CustomAgents: map[string]harness.AgentConfig{"reader": {Description: "inspect", SystemPrompt: "inspect", Tools: []string{"mcp_fixture_lookup"}}}}
			cfg.PermissionRules = rules
			engine, err := New(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			s.Engine = engine
			s.PermissionRules = rules
			mode := harness.ApprovalFullAccess
			if entry == "ask-role" || entry == "ask-delegation" {
				mode = harness.ApprovalAuto
			}
			if _, err = s.SetConfigOption(ctx, "owner", a.ID, "approval", mode); err != nil {
				t.Fatal(err)
			}
			prompts := runPermissionTurn(t, s, "owner", a.ID, harness.RejectOnce)
			wantPrompts, wantEffects := int32(0), int32(0)
			switch entry {
			case "ask-role", "ask-delegation":
				wantPrompts = 1
			case "allowed-role":
				wantEffects = 1
			}
			wantChild := entry != "root" && entry != "deny-delegation" && entry != "ask-delegation"
			if childStarted.Load() != wantChild {
				t.Errorf("child started=%v, want %v", childStarted.Load(), wantChild)
			}
			if target.calls.Load() != wantEffects || prompts != wantPrompts {
				t.Errorf("entry=%s rule=%+v calls=%d prompts=%d", entry, rules[0], target.calls.Load(), prompts)
			}
		})
	}
}

func TestPermissionRegressionForcedAsk(t *testing.T) {
	var effects atomic.Int32
	underlying := &namedBuiltinTool{Native: toolidentity.Builtin("read_file"), name: "read_file", calls: &effects}
	arg := `{"path":".env"}`
	s, a, _ := runtimeWithDurableInteractionMode(t, permissionScript("read_file", []string{arg, arg}), underlying, false, harness.PermissionModeAuto)
	rules := harness.PermissionRuleSet{{Action: harness.PermissionActionAsk, PathPattern: "**/.env"}}
	s.Engine.(*Engine).config.PermissionRules = rules
	s.PermissionRules = rules
	if n := runPermissionTurn(t, s, "owner", a.ID, harness.AllowAlways); n != 1 {
		t.Fatalf("first prompt count %d", n)
	}
	n := runPermissionTurn(t, s, "owner", a.ID, harness.RejectOnce)
	if n != 1 || effects.Load() != 1 || len(rememberedRules(t, s)) != 0 {
		t.Errorf("second force-ask request: prompts=%d effects=%d", n, effects.Load())
	}
}

func TestPermissionRegressionStaticDenyReceipt(t *testing.T) {
	for _, policy := range []string{"static-deny", "manual-reject"} {
		t.Run(policy, func(t *testing.T) {
			var calls atomic.Int32
			backend := &permissionBackend{}
			b, err := htools.BashTool(backend, harness.SandboxPowerShell)
			if err != nil {
				t.Fatal(err)
			}
			m := permissionScript("bash", []string{`{"command":"git branch"}`})
			s, a, native := runtimeWithDurableInteractionMode(t, m, HostTool(b), false, harness.PermissionModeAsk)
			if policy == "static-deny" {
				s.PermissionRules = harness.PermissionRuleSet{{Action: harness.PermissionActionDeny, Tool: "bash", Note: "test deny"}}
				s.Engine.(*Engine).config.PermissionRules = s.PermissionRules
			}
			res, err := s.Run(context.Background(), "owner", a.ID, []harness.Content{{Type: "text", Text: "permission test"}}, nil, func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
				calls.Add(1)
				return harness.RejectOnce, nil
			})
			var count int
			var raw []byte
			if err := native.DB().QueryRow("SELECT COUNT(*), receipt FROM harness_tool_receipts").Scan(&count, &raw); err != nil {
				t.Fatal(err)
			}
			var receipt harness.ToolReceipt
			if err := json.Unmarshal(raw, &receipt); err != nil {
				t.Fatal(err)
			}
			wantPrompts := int32(0)
			if policy == "manual-reject" {
				wantPrompts = 1
			}
			if err != nil || res.StopReason != "end_turn" || count != 1 || calls.Load() != wantPrompts || backend.observed != "" ||
				receipt.State != harness.ReceiptNotExecuted || receipt.FailureCode != "permission" {
				t.Errorf("result=%+v err=%v prompts=%d receipts=%d receipt=%+v backend=%q", res, err, calls.Load(), count, receipt, backend.observed)
			}
		})
	}
}

func TestPermissionRegressionNativeTaskWaitDeny(t *testing.T) {
	var events []harness.RunEvent
	sink := &eventSink{active: map[string]string{}, finished: map[string]bool{}, callback: func(_ context.Context, e harness.RunEvent) error {
		events = append(events, e)
		return nil
	}}
	m := &toolMiddleware{sink: sink, durableTaskWait: true, trusted: map[string]bool{"task_wait": true},
		permissionRules: harness.PermissionRuleSet{{Action: harness.PermissionActionDeny, Tool: "task_wait"}}}
	tc := &adk.ToolContext{Name: "task_wait", CallID: "wait"}
	if err := m.start(t.Context(), tc, "{}"); !m.toolStartDenied(err) {
		t.Fatalf("native wait was not rejected: %v", err)
	}
	if len(events) != 2 || events[0].Kind != "tool_start" || events[1].Kind != "tool_end" ||
		events[1].Receipt == nil || events[1].Receipt.State != harness.ReceiptNotExecuted {
		t.Fatalf("unexpected wait events %+v", events)
	}
}

func TestPermissionRegressionDenialReceiptFailurePropagates(t *testing.T) {
	failed := errors.New("test receipt write failed")
	sink := &eventSink{active: map[string]string{}, finished: map[string]bool{}, callback: func(_ context.Context, e harness.RunEvent) error {
		if e.Kind == "tool_end" {
			return failed
		}
		return nil
	}}
	m := &toolMiddleware{sink: sink, permissionRules: harness.PermissionRuleSet{{Action: harness.PermissionActionDeny, Tool: "bash"}}}
	err := m.start(t.Context(), &adk.ToolContext{Name: "bash", CallID: "test"}, `{"command":"git status"}`)
	if !errors.Is(err, failed) || m.toolStartDenied(err) {
		t.Fatalf("receipt persistence failure was swallowed: %v", err)
	}
}

func TestPermissionRegressionDynamicMCPOrigins(t *testing.T) {
	const name = "mcp_fixture_lookup"
	m := &toolMiddleware{sink: &eventSink{}, permissionMode: harness.PermissionModeAuto,
		permissionRules: harness.PermissionRuleSet{{Action: harness.PermissionActionDeny, Tool: "mcp:fixture/lookup"}}}
	target := &permissionMCPTool{}
	injected, _, err := m.BeforeAgent(t.Context(), &adk.ChatModelAgentContext{Tools: []tool.BaseTool{target}})
	if err != nil {
		t.Fatal(err)
	}
	batch := context.WithValue(t.Context(), mcpBatchKey{}, map[string]tool.BaseTool{name: target})
	for _, ctx := range []context.Context{injected, batch} {
		p := m.requestFor(ctx, &adk.ToolContext{Name: name}, json.RawMessage("{}"))
		if action, _, _ := m.permissionRules.Evaluate(p, ""); action != harness.PermissionActionDeny || p.TrustedBuiltin {
			t.Fatalf("dynamic tool lost its origin: %+v", p)
		}
	}
	if origin := m.mcpOrigin(t.Context(), name); origin.Server != "" {
		t.Fatal("injected tool escaped its invocation")
	}
}
