package deerflow

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/localhost"
	hr "github.com/omengye/deerflow-acp/go-harness/internal/runtime"
)

func TestManagementPermissionsRememberedListDeleteClear(t *testing.T) {
	ctx := context.Background()
	engine := engineFunc(func(ctx context.Context, r harness.RunRequest, emit harness.EventHandler, permission harness.PermissionHandler) (harness.RunResult, error) {
		args, _ := json.Marshal(map[string]string{"command": r.Input[0].Text})
		if err := emit(ctx, harness.RunEvent{Kind: "tool_start", ToolCallID: "call", ToolName: "bash", Status: "pending", Arguments: args}); err != nil {
			return harness.RunResult{}, err
		}
		decision, err := permission(ctx, harness.PermissionRequest{ToolName: "bash", ToolCallID: "call", TrustedBuiltin: true, Arguments: args})
		if err != nil || decision != harness.AllowAlways {
			t.Errorf("unexpected permission %s: %v", decision, err)
		}
		if err := emit(ctx, harness.RunEvent{Kind: "tool_execute", ToolCallID: "call", ToolName: "bash", Status: "in_progress"}); err != nil {
			return harness.RunResult{}, err
		}
		return harness.RunResult{StopReason: "end_turn"}, emit(ctx, harness.RunEvent{Kind: "tool_end", ToolCallID: "call", ToolName: "bash", Status: "completed"})
	})
	c, err := Open(ctx, Config{DataDir: t.TempDir(), Engine: engine, PermissionMode: harness.PermissionModeAsk})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	session, err := c.NewSession(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	run := func(command string, wantPrompt bool) {
		t.Helper()
		prompt := false
		_, err := c.Run(ctx, session.ID, []harness.Content{{Type: "text", Text: command}}, nil, func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
			prompt = true
			return harness.AllowAlways, nil
		})
		if err != nil || prompt != wantPrompt {
			t.Fatalf("prompt=%v, want %v: %v", prompt, wantPrompt, err)
		}
	}
	run("private-first", true)
	run("private-second", true)
	run("private-first", false)

	req := func(op string, extra map[string]any) localhost.ManagementRequest {
		fields := map[string]json.RawMessage{"operation": json.RawMessage(`"` + op + `"`)}
		for k, v := range extra {
			raw, _ := json.Marshal(v)
			fields[k] = raw
		}
		return localhost.ManagementRequest{Operation: op, Fields: fields}
	}

	listed, err := c.ManageLocal(ctx, req("permissions.remembered.list", nil))
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	rules := listed.(map[string]any)["rules"].([]hr.RememberedPermission)
	if len(rules) != 2 {
		t.Fatalf("expected 2 remembered rules, got %+v", rules)
	}

	raw, err := json.Marshal(rules)
	if err != nil || strings.Contains(string(raw), "private-") || rules[0].SessionID != session.ID || rules[0].ID == "" {
		t.Fatalf("invalid public approval summaries %s %v", raw, err)
	}
	deleted, err := c.ManageLocal(ctx, req("permissions.remembered.delete", map[string]any{"id": rules[0].ID}))
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if deleted.(map[string]any)["removed"] != true {
		t.Fatalf("expected removed=true, got %+v", deleted)
	}
	afterDelete := deleted.(map[string]any)["rules"].([]hr.RememberedPermission)
	if len(afterDelete) != 1 || afterDelete[0].ID != rules[1].ID {
		t.Fatalf("expected only second ID remaining, got %+v", afterDelete)
	}

	cleared, err := c.ManageLocal(ctx, req("permissions.remembered.clear", nil))
	if err != nil {
		t.Fatalf("clear: %v", err)
	}
	if len(cleared.(map[string]any)["rules"].([]hr.RememberedPermission)) != 0 {
		t.Fatalf("expected empty after clear, got %+v", cleared)
	}
	run("private-first", true)
	run("private-second", true)
	run("git status --short\ngit diff", true)
	run("curl -H 'Authorization: Bearer should-never-appear'", true)
	preview, err := c.ManageLocal(ctx, req("permissions.remembered.list", map[string]any{"include_commands": true}))
	if err != nil {
		t.Fatal(err)
	}
	shown, hidden := false, false
	for _, r := range preview.(map[string]any)["rules"].([]hr.RememberedPermission) {
		value, err := c.ManageLocal(ctx, req("permissions.remembered.command", map[string]any{"id": r.ID}))
		if err != nil || r.Command == nil {
			t.Fatal("missing command projection", err)
		}
		view := value.(hr.CommandView)
		if view.Status != r.Command.Status || strings.Contains(view.Text+r.Command.Text, "should-never-appear") {
			t.Fatal("unsafe projection")
		}
		switch {
		case view.Status == "hidden":
			hidden = view.Text == "" && r.Command.Text == ""
		case view.Text == "git status --short\ngit diff":
			shown = r.Command.Text == "git status --short…"
		}
	}
	if !shown || !hidden {
		t.Fatal("expected both a safe preview and a hidden command")
	}
	for _, bad := range []localhost.ManagementRequest{
		req("permissions.audit.command", map[string]any{"seq": 0}),
		req("permissions.audit.command", map[string]any{"seq": 1, "run_id": "unrelated"}),
		req("permissions.remembered.command", map[string]any{"id": rules[0].ID}),
		req("permissions.remembered.list", map[string]any{"include_commands": "true"}),
	} {
		if _, err = c.ManageLocal(ctx, bad); err == nil {
			t.Fatal("invalid command lookup accepted", bad.Operation)
		}
	}
}
