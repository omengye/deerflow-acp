package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/acp/protocol"
	hr "github.com/omengye/deerflow-acp/go-harness/internal/runtime"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
)

func configValues(t *testing.T, raw json.RawMessage) map[string]string {
	t.Helper()
	var response struct {
		Options []harness.ConfigOption `json:"configOptions"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		t.Fatal(err)
	}
	values := make(map[string]string)
	for _, option := range response.Options {
		values[option.ID] = option.CurrentValue
	}
	return values
}

func (c *client) configure(t *testing.T, sid, key, value string) map[string]string {
	t.Helper()
	id := c.request(t, "session/set_config_option", map[string]any{"sessionId": sid, "configId": key, "value": value})
	event := update(t, c.read(t), sid, "config_option_update")
	_ = event
	values := configValues(t, c.success(t, id))
	if values[key] != value {
		t.Fatalf("configuration %s=%q want %q", key, values[key], value)
	}
	return values
}

func TestNewSessionAdvertisesModelChoicesAndCurrentValue(t *testing.T) {
	f := newFixture(t, engineFunc(func(context.Context, harness.RunRequest, harness.EventHandler, harness.PermissionHandler) (harness.RunResult, error) {
		return harness.RunResult{StopReason: "end_turn"}, nil
	}))
	f.service.Model = "default-model"
	f.service.Settings.Models = []harness.ConfigValue{
		{Value: "default-model", Name: "Relay / Default Model", Supplier: &harness.ModelSupplier{ID: "relay", Name: "Relay"}},
		{Value: "alternate-model", Name: "Alternate Model"},
	}
	c := connect(t, f.service)
	c.initialize(t)
	id := c.request(t, "session/new", map[string]any{"cwd": f.cwd, "mcpServers": []any{}})
	var response struct {
		SessionID     string                 `json:"sessionId"`
		ConfigOptions []harness.ConfigOption `json:"configOptions"`
	}
	if err := json.Unmarshal(c.success(t, id), &response); err != nil {
		t.Fatal(err)
	}
	if response.SessionID == "" {
		t.Fatal("session/new omitted sessionId")
	}
	for _, option := range response.ConfigOptions {
		if option.ID != "model" {
			continue
		}
		if option.Category != "model" || option.Type != "select" || option.CurrentValue != "default-model" {
			t.Fatalf("model option cannot be parsed by ACP model picker: %+v", option)
		}
		if len(option.Options) != 2 || option.Options[0].Value != "default-model" || option.Options[1].Value != "alternate-model" {
			t.Fatalf("model choices missing from session/new: %+v", option.Options)
		}
		meta, _ := option.Meta["deerflow"].(map[string]any)
		want := map[string]any{"default-model": map[string]any{"id": "relay", "name": "Relay"}}
		if suppliers := meta["modelSuppliers"]; !reflect.DeepEqual(suppliers, want) {
			t.Fatalf("unexpected public supplier metadata: %+v", suppliers)
		}
		return
	}
	t.Fatal("session/new omitted the model config option")
}

func TestConfigurationMetadataPersistsAcrossRuntimeRestart(t *testing.T) {
	observed := make(chan harness.Session, 2)
	engine := engineFunc(func(_ context.Context, req harness.RunRequest, _ harness.EventHandler, _ harness.PermissionHandler) (harness.RunResult, error) {
		observed <- req.Session
		return harness.RunResult{StopReason: "end_turn"}, nil
	})
	f := newFixture(t, engine)
	f.service.Settings = hr.ConfigSettings{Models: []harness.ConfigValue{{Value: "alternate-model", Name: "Alternate"}}, EnableSubagents: true, DefaultSubagents: true}
	c := connect(t, f.service)
	c.initialize(t)
	sid := c.newSession(t, f.cwd)
	values := c.configure(t, sid, "model", "alternate-model")
	if values["approval"] != "ask" || values["subagent"] != "on" || values["thinking"] != "" {
		t.Fatalf("metadata=%v", values)
	}
	c.configure(t, sid, "approval", "read_only")
	c.configure(t, sid, "subagent", "off")
	bad := c.request(t, "session/set_config_option", map[string]any{"sessionId": sid, "configId": "model", "value": "not-allowlisted"})
	if msg := c.response(t, bad); msg.Error == nil || msg.Error.Code != protocol.InvalidParams {
		t.Fatalf("invalid model=%+v", msg)
	}
	id := c.request(t, "session/prompt", promptParams(sid, "inspect"))
	stopReason(t, c.success(t, id), "end_turn")
	x := <-observed
	if x.Model != "alternate-model" || x.ApprovalMode != "read_only" || x.Subagents || x.ConfigVersion != 4 {
		t.Fatalf("runtime session=%+v", x)
	}
	_ = c.in.Close()
	select {
	case <-c.finished:
	case <-time.After(5 * time.Second):
		t.Fatal("disconnect incomplete")
	}
	if err := f.db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sqlite.Open(filepath.Join(filepath.Dir(f.cwd), "state", "harness.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store, err := hr.NewStore(context.Background(), db.DB())
	if err != nil {
		t.Fatal(err)
	}
	restarted := hr.NewService(store, engine, "fake-model")
	restarted.Settings = f.service.Settings
	next := connect(t, restarted)
	next.initialize(t)
	resume := next.request(t, "session/resume", map[string]any{"sessionId": sid, "cwd": f.cwd, "mcpServers": []any{}})
	values = configValues(t, next.success(t, resume))
	if values["model"] != "alternate-model" || values["approval"] != "read_only" || values["subagent"] != "off" {
		t.Fatalf("restored config=%v", values)
	}
}

func TestGlobalApprovalCanBeSelectedAndResumedThroughACP(t *testing.T) {
	f := newFixture(t, engineFunc(func(context.Context, harness.RunRequest, harness.EventHandler, harness.PermissionHandler) (harness.RunResult, error) {
		return harness.RunResult{StopReason: "end_turn"}, nil
	}))
	c := connect(t, f.service)
	c.initialize(t)
	sid := c.newSession(t, f.cwd)
	c.configure(t, sid, "approval", harness.ApprovalGlobal)
	_ = c.in.Close()
	select {
	case <-c.finished:
	case <-time.After(5 * time.Second):
		t.Fatal("disconnect incomplete")
	}
	next := connect(t, f.service)
	next.initialize(t)
	id := next.request(t, "session/resume", map[string]any{"sessionId": sid, "cwd": f.cwd, "mcpServers": []any{}})
	if values := configValues(t, next.success(t, id)); values["approval"] != harness.ApprovalGlobal {
		t.Fatalf("global policy lost on resume: %v", values)
	}
}

func TestConfigurationConflictsCancelAndCachedPermissionReset(t *testing.T) {
	f := newFixture(t, engineFunc(func(ctx context.Context, _ harness.RunRequest, emit harness.EventHandler, permission harness.PermissionHandler) (harness.RunResult, error) {
		decision, err := callTestPermission(ctx, emit, permission, harness.PermissionRequest{ToolCallID: "call", ToolName: "write_file", Arguments: json.RawMessage(`{"path":"x"}`)})
		if err != nil {
			return harness.RunResult{}, err
		}
		if err = emit(ctx, harness.RunEvent{Kind: "text_delta", Text: string(decision)}); err != nil {
			return harness.RunResult{}, err
		}
		return harness.RunResult{StopReason: "end_turn"}, nil
	}))
	f.service.Settings.Models = []harness.ConfigValue{{Value: "other", Name: "Other"}}
	c := connect(t, f.service)
	c.initialize(t)
	sid := c.newSession(t, f.cwd)
	first := c.request(t, "session/prompt", promptParams(sid, "write"))
	update(t, c.read(t), sid, "tool_call")
	permission := c.read(t)
	if permission.Method != "session/request_permission" {
		t.Fatalf("permission=%+v", permission)
	}
	conflict := c.request(t, "session/set_config_option", map[string]any{"sessionId": sid, "configId": "approval", "value": "allow_always"})
	if msg := c.response(t, conflict); msg.Error == nil || msg.Error.Code != protocol.ServerBusy {
		t.Fatalf("active reconfiguration=%+v", msg)
	}
	c.send(t, map[string]any{"jsonrpc": "2.0", "id": permission.ID, "result": map[string]any{"outcome": map[string]string{"outcome": "selected", "optionId": "allow_always"}}})
	update(t, c.read(t), sid, "tool_call_update")
	update(t, c.read(t), sid, "tool_call_update")
	update(t, c.read(t), sid, "agent_message_chunk")
	stopReason(t, c.success(t, first), "end_turn")
	second := c.request(t, "session/prompt", promptParams(sid, "repeat"))
	update(t, c.read(t), sid, "tool_call")
	update(t, c.read(t), sid, "tool_call_update")
	update(t, c.read(t), sid, "tool_call_update")
	// The cached approval emits text without a second reverse request.
	update(t, c.read(t), sid, "agent_message_chunk")
	stopReason(t, c.success(t, second), "end_turn")
	c.configure(t, sid, "model", "other")
	third := c.request(t, "session/prompt", promptParams(sid, "repeat after configuration"))
	update(t, c.read(t), sid, "tool_call")
	permission2 := c.read(t)
	if permission2.Method != "session/request_permission" {
		t.Fatalf("old approval survived config change: %+v", permission2)
	}
	var requestMeta struct {
		Meta struct {
			Deerflow struct {
				ConfigVersion int64 `json:"configVersion"`
			} `json:"deerflow"`
		} `json:"_meta"`
	}
	if err := json.Unmarshal(permission2.Params, &requestMeta); err != nil {
		t.Fatal(err)
	}
	if requestMeta.Meta.Deerflow.ConfigVersion != 2 {
		t.Fatalf("approval config version=%d", requestMeta.Meta.Deerflow.ConfigVersion)
	}
	c.notify(t, "session/cancel", map[string]any{"sessionId": sid})
	update(t, c.read(t), sid, "tool_call_update")
	stopReason(t, c.success(t, third), "cancelled")
	c.configure(t, sid, "approval", "reject_always")
	fourth := c.request(t, "session/prompt", promptParams(sid, "reject without asking"))
	update(t, c.read(t), sid, "tool_call")
	update(t, c.read(t), sid, "tool_call_update")
	event := update(t, c.read(t), sid, "agent_message_chunk")
	if chunkText(t, event) != "reject_once" {
		t.Fatalf("decision=%q", chunkText(t, event))
	}
	stopReason(t, c.success(t, fourth), "end_turn")
}

func TestDeploymentAllRequiresACPApprovalForReadTool(t *testing.T) {
	f := newFixture(t, engineFunc(func(ctx context.Context, _ harness.RunRequest, emit harness.EventHandler, permission harness.PermissionHandler) (harness.RunResult, error) {
		decision, err := callTestPermission(ctx, emit, permission, harness.PermissionRequest{ToolCallID: "read", ToolName: "read_file", Arguments: json.RawMessage(`{"path":"note.txt"}`)})
		if err != nil {
			return harness.RunResult{}, err
		}
		if err := emit(ctx, harness.RunEvent{Kind: "text_delta", Text: string(decision)}); err != nil {
			return harness.RunResult{}, err
		}
		return harness.RunResult{StopReason: "end_turn"}, nil
	}))
	f.service.PermissionMode = harness.PermissionModeAll
	c := connect(t, f.service)
	c.initialize(t)
	sid := c.newSession(t, f.cwd)
	first := c.request(t, "session/prompt", promptParams(sid, "read"))
	update(t, c.read(t), sid, "tool_call")
	permission := c.read(t)
	if permission.Method != "session/request_permission" {
		t.Fatalf("all mode did not ask for read permission: %+v", permission)
	}
	c.send(t, map[string]any{"jsonrpc": "2.0", "id": permission.ID, "result": map[string]any{"outcome": map[string]string{"outcome": "selected", "optionId": "allow_once"}}})
	update(t, c.read(t), sid, "tool_call_update")
	update(t, c.read(t), sid, "tool_call_update")
	if event := update(t, c.read(t), sid, "agent_message_chunk"); chunkText(t, event) != "allow_once" {
		t.Fatalf("approval response=%s", chunkText(t, event))
	}
	stopReason(t, c.success(t, first), "end_turn")
	c.configure(t, sid, "approval", "allow_always")
	second := c.request(t, "session/prompt", promptParams(sid, "read again"))
	update(t, c.read(t), sid, "tool_call")
	update(t, c.read(t), sid, "tool_call_update")
	update(t, c.read(t), sid, "tool_call_update")
	if event := update(t, c.read(t), sid, "agent_message_chunk"); chunkText(t, event) != "allow_once" {
		t.Fatalf("session allowance response=%s", chunkText(t, event))
	}
	stopReason(t, c.success(t, second), "end_turn")
}

func TestBudgetLimitAndEstimatedUsageUseStableProtocolMetadata(t *testing.T) {
	f := newFixture(t, engineFunc(func(ctx context.Context, _ harness.RunRequest, emit harness.EventHandler, _ harness.PermissionHandler) (harness.RunResult, error) {
		for _, e := range []harness.RunEvent{{Kind: "usage", Usage: &harness.Usage{InputTokens: 10, OutputTokens: 2, TotalTokens: 12, Estimated: true}}, {Kind: "usage", Usage: &harness.Usage{InputTokens: 5, OutputTokens: 1, TotalTokens: 6}}, {Kind: "budget_exhausted", Text: "run tokens budget exhausted"}} {
			if err := emit(ctx, e); err != nil {
				return harness.RunResult{}, err
			}
		}
		return harness.RunResult{StopReason: "max_tokens", Limit: "tokens"}, nil
	}))
	c := connect(t, f.service)
	c.initialize(t)
	sid := c.newSession(t, f.cwd)
	id := c.request(t, "session/prompt", promptParams(sid, "bounded turn"))
	event := update(t, c.read(t), sid, "agent_message_chunk")
	if chunkText(t, event) != "run tokens budget exhausted" {
		t.Fatal("budget notice missing")
	}
	raw := c.success(t, id)
	stopReason(t, raw, "max_tokens")
	var response struct {
		Meta struct {
			Deerflow struct {
				Limit string        `json:"limit"`
				Usage harness.Usage `json:"usage"`
			} `json:"deerflow"`
		} `json:"_meta"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		t.Fatal(err)
	}
	got := response.Meta.Deerflow
	if got.Limit != "tokens" || got.Usage.TotalTokens != 18 || got.Usage.InputTokens != 15 || !got.Usage.Estimated {
		t.Fatalf("budget metadata=%+v", got)
	}
}

func TestExplicitApprovalModesAndPlanGuard(t *testing.T) {
	f := newFixture(t, engineFunc(func(ctx context.Context, req harness.RunRequest, emit harness.EventHandler, permission harness.PermissionHandler) (harness.RunResult, error) {
		name := req.Input[0].Text
		decision, err := callTestPermission(ctx, emit, permission, harness.PermissionRequest{ToolCallID: "call", ToolName: name, Arguments: json.RawMessage(`{}`), TrustedBuiltin: name == "read_file" || name == "search_files" || name == "write_file"})
		if err != nil {
			return harness.RunResult{}, err
		}
		if err = emit(ctx, harness.RunEvent{Kind: "text_delta", Text: string(decision)}); err != nil {
			return harness.RunResult{}, err
		}
		return harness.RunResult{StopReason: "end_turn"}, nil
	}))
	c := connect(t, f.service)
	c.initialize(t)
	sid := c.newSession(t, f.cwd)
	run := func(tool, want string) {
		t.Helper()
		id := c.request(t, "session/prompt", promptParams(sid, tool))
		update(t, c.read(t), sid, "tool_call")
		if want == "allow_once" {
			update(t, c.read(t), sid, "tool_call_update")
		}
		update(t, c.read(t), sid, "tool_call_update")
		event := update(t, c.read(t), sid, "agent_message_chunk")
		if chunkText(t, event) != want {
			t.Fatalf("tool %s decision=%s want=%s", tool, chunkText(t, event), want)
		}
		stopReason(t, c.success(t, id), "end_turn")
	}
	c.configure(t, sid, "approval", "allow_always")
	run("mcp_untrusted_write", "allow_once")
	mode := c.request(t, "session/set_mode", map[string]any{"sessionId": sid, "modeId": "plan"})
	update(t, c.read(t), sid, "current_mode_update")
	c.success(t, mode)
	run("mcp_untrusted_read_hint", "reject_once")
	run("write_file", "reject_once")
	run("read_file", "allow_once")
	mode = c.request(t, "session/set_mode", map[string]any{"sessionId": sid, "modeId": "default"})
	update(t, c.read(t), sid, "current_mode_update")
	c.success(t, mode)
	c.configure(t, sid, "approval", "read_only")
	run("search_files", "allow_once")
	run("mcp_server_read_file", "reject_once")
}

// Configuration fixtures still honor the engine's durable lifecycle contract.
func callTestPermission(ctx context.Context, emit harness.EventHandler, permission harness.PermissionHandler, p harness.PermissionRequest) (harness.PermissionDecision, error) {
	if err := emit(ctx, harness.RunEvent{Kind: "tool_start", ToolCallID: p.ToolCallID, ToolName: p.ToolName, Status: "pending", Arguments: p.Arguments}); err != nil {
		return "", err
	}
	decision, err := permission(ctx, p)
	if err == nil && decision == harness.PermissionCancelled {
		err = context.Canceled
	}
	status := "failed"
	if err == nil && (decision == harness.AllowOnce || decision == harness.AllowAlways) {
		err = emit(ctx, harness.RunEvent{Kind: "tool_execute", ToolCallID: p.ToolCallID, ToolName: p.ToolName, Status: "in_progress"})
		if err == nil {
			status = "completed"
		}
	}
	err = errors.Join(err, emit(context.WithoutCancel(ctx), harness.RunEvent{Kind: "tool_end", ToolCallID: p.ToolCallID, ToolName: p.ToolName, Status: status}))
	return decision, err
}

func TestForcedPermissionOffersOnlySingleUseOptions(t *testing.T) {
	f := newFixture(t, engineFunc(func(ctx context.Context, _ harness.RunRequest, emit harness.EventHandler, permission harness.PermissionHandler) (harness.RunResult, error) {
		_, err := callTestPermission(ctx, emit, permission, harness.PermissionRequest{ToolCallID: "read", ToolName: "read_file", TrustedBuiltin: true, Arguments: json.RawMessage(`{"path":".env"}`)})
		return harness.RunResult{StopReason: "end_turn"}, err
	}))
	f.service.PermissionMode = harness.PermissionModeDangerous
	f.service.PermissionRules = harness.PermissionRuleSet{{Action: harness.PermissionActionAsk, PathPattern: "**/.env"}}
	c := connect(t, f.service)
	c.initialize(t)
	sid := c.newSession(t, f.cwd)
	c.configure(t, sid, "approval", "allow_always")
	for range 2 {
		id := c.request(t, "session/prompt", promptParams(sid, "read"))
		update(t, c.read(t), sid, "tool_call")
		permission := c.read(t)
		var req struct {
			Options []struct {
				ID string `json:"optionId"`
			} `json:"options"`
		}
		if permission.Method != "session/request_permission" || json.Unmarshal(permission.Params, &req) != nil ||
			len(req.Options) != 2 || req.Options[0].ID != "allow_once" || req.Options[1].ID != "reject_once" {
			t.Fatalf("unexpected forced permission request %s", permission.Params)
		}
		c.send(t, map[string]any{"jsonrpc": "2.0", "id": permission.ID, "result": map[string]any{"outcome": map[string]string{"outcome": "selected", "optionId": "allow_once"}}})
		update(t, c.read(t), sid, "tool_call_update")
		update(t, c.read(t), sid, "tool_call_update")
		stopReason(t, c.success(t, id), "end_turn")
	}
}
