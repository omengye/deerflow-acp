package runtime

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestPermissionSessionDecisionIdentity(t *testing.T) {
	s := &Service{PermissionMode: harness.PermissionModeAuto}
	session := harness.Session{ID: "session", CWD: t.TempDir(), ApprovalMode: harness.ApprovalAsk, ConfigVersion: 1}
	req := harness.PermissionRequest{ToolName: "lookup", MCPServer: "fixture", MCPTool: "lookup", Arguments: json.RawMessage(`{"query":"abc"}`), ConfigVersion: 1}
	check := func(owner string, x harness.Session, p harness.PermissionRequest, wantPrompt bool) {
		t.Helper()
		called := false
		d, err := s.executionPermission(t.Context(), owner, x, p, func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
			called = true
			return harness.AllowAlways, nil
		})
		if err != nil || d != harness.AllowAlways || called != wantPrompt {
			t.Fatalf("prompt=%t, want %t, decision=%q, err=%v", called, wantPrompt, d, err)
		}
	}
	check("owner", session, req, true)
	req.ID, req.ToolCallID, req.RunID = "new", "call", "run"
	check("owner", session, req, false)
	check("owner/other", session, req, true)
	for _, change := range []func(*harness.Session){
		func(x *harness.Session) { x.ID = "second" },
		func(x *harness.Session) { x.CWD = t.TempDir() },
		func(x *harness.Session) { x.ConfigVersion++ },
	} {
		x := session
		change(&x)
		check("owner", x, req, true)
	}
	for _, change := range []func(*harness.PermissionRequest){
		func(p *harness.PermissionRequest) { p.Arguments = json.RawMessage(`{"query":"def"}`) },
		func(p *harness.PermissionRequest) { p.MCPServer = "other" },
		func(p *harness.PermissionRequest) { p.MCPTool = "other" },
		func(p *harness.PermissionRequest) { p.ToolName = "other" },
		func(p *harness.PermissionRequest) { p.TrustedBuiltin = true },
	} {
		p := req
		change(&p)
		check("owner", session, p, true)
	}
	s.clearDecisions("owner", "")
	check("owner/other", session, req, false)
	check("owner", session, req, true)
}

func TestPermissionRulesOutrankCachedDecision(t *testing.T) {
	s := &Service{PermissionMode: harness.PermissionModeAuto}
	x := harness.Session{ID: "session", CWD: t.TempDir(), ApprovalMode: harness.ApprovalAsk}
	p := harness.PermissionRequest{ToolName: "bash", TrustedBuiltin: true, Arguments: json.RawMessage(`{"command":"git status"}`)}
	calls := 0
	approve := func(_ context.Context, request harness.PermissionRequest) (harness.PermissionDecision, error) {
		calls++
		if request.OnceOnly != (calls > 1) {
			t.Errorf("call %d onceOnly=%v", calls, request.OnceOnly)
		}
		return harness.AllowAlways, nil
	}
	check := func(want harness.PermissionDecision, prompts int) {
		t.Helper()
		d, err := s.executionPermission(t.Context(), "owner", x, p, approve)
		if err != nil || d != want || calls != prompts {
			t.Fatalf("decision=%s, err=%v, prompts=%d", d, err, calls)
		}
	}
	check(harness.AllowAlways, 1)
	check(harness.AllowAlways, 1)
	if _, fixed := s.BackgroundConfiguredPermission(x, p); fixed {
		t.Fatal("background inherited a foreground decision")
	}
	s.PermissionRules = harness.PermissionRuleSet{{Tool: "bash", Action: harness.PermissionActionAsk}}
	check(harness.AllowOnce, 2)
	check(harness.AllowOnce, 3)
	s.PermissionRules[0].Action = harness.PermissionActionDeny
	check(harness.RejectOnce, 3)
	s.PermissionRules[0].Action = harness.PermissionActionAllow
	// Under Ask, an allow rule does not suppress the prompt. Here we reuse
	// the earlier exact grant once the forced prompt/deny rule is gone.
	check(harness.AllowAlways, 3)
	x.ReadOnly = true
	check(harness.RejectOnce, 3)
	s.PermissionRules[0].Action = harness.PermissionActionAsk
	check(harness.RejectOnce, 3)
}

func TestPermissionRevokeDuringCacheHitCannotRestoreApproval(t *testing.T) {
	s := &Service{PermissionMode: harness.PermissionModeAuto}
	x := harness.Session{ID: "session", CWD: t.TempDir(), ApprovalMode: harness.ApprovalAsk}
	p := harness.PermissionRequest{ToolName: "write_file", TrustedBuiltin: true, Arguments: json.RawMessage(`{"path":"a"}`)}
	approve := func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
		return harness.AllowAlways, nil
	}
	if _, err := s.executionPermission(t.Context(), "owner", x, p, approve); err != nil {
		t.Fatal(err)
	}
	decision, key, err := s.choosePermission(t.Context(), "owner", x, p, nil)
	removed, revokeErr := s.RevokePermissions(t.Context(), "")
	if err != nil || decision != harness.AllowAlways || !removed || revokeErr != nil {
		t.Fatalf("decision=%v err=%v", decision, err)
	}
	s.rememberPermission(t.Context(), key, p, decision)
	if d, err := s.executionPermission(t.Context(), "owner", x, p, nil); d != harness.RejectOnce || err != nil {
		t.Fatalf("revoked decision restored: %v %v", d, err)
	}
}

func TestEvaluatePermissionPolicyDowngradesAllowInSensitiveWorkspace(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Skip("no user home directory")
	}
	rules := harness.PermissionRuleSet{
		{Action: harness.PermissionActionAllow, Tool: "bash", CommandPrefix: "git status"},
		{Action: harness.PermissionActionDeny, Tool: "bash", CommandPattern: `rm\s+-rf`},
	}
	session := harness.Session{CWD: home, ApprovalMode: harness.ApprovalAuto}
	s := &Service{PermissionMode: harness.PermissionModeAuto, PermissionRules: rules}
	rawAllow, _ := json.Marshal(map[string]string{"command": "git status"})
	if d, handled := s.configuredPermission(session, harness.PermissionRequest{ToolName: "bash", TrustedBuiltin: true, Arguments: rawAllow}); handled {
		t.Fatalf("Allow rule in bare home root must downgrade to Ask, got %q handled=%v", d, handled)
	}
	// Auto on write_file must also downgrade to Ask in bare home root.
	rawWrite, _ := json.Marshal(map[string]string{"path": "notes.txt"})
	if d, handled := s.configuredPermission(session, harness.PermissionRequest{ToolName: "write_file", TrustedBuiltin: true, Arguments: rawWrite}); handled {
		t.Fatalf("Auto in bare home root must downgrade to Ask, got %q handled=%v", d, handled)
	}
	for range 2 {
		p := harness.PermissionRequest{ToolName: "bash", TrustedBuiltin: true, Arguments: rawAllow}
		d, err := s.executionPermission(t.Context(), "owner", session, p, func(_ context.Context, req harness.PermissionRequest) (harness.PermissionDecision, error) {
			if !req.OnceOnly {
				t.Error("sensitive workspace offered a persistent approval")
			}
			return harness.AllowAlways, nil
		})
		if err != nil || d != harness.AllowOnce || len(s.decisions) != 0 {
			t.Fatalf("sensitive permission: decision=%s error=%v decisions=%d", d, err, len(s.decisions))
		}
	}
	// Deny rule still immediately blocks even in sensitive workspace.
	rawDeny, _ := json.Marshal(map[string]string{"command": "rm -rf /tmp/x"})
	if d, handled := s.configuredPermission(session, harness.PermissionRequest{ToolName: "bash", TrustedBuiltin: true, Arguments: rawDeny}); !handled || d != harness.RejectOnce {
		t.Fatalf("Deny rule must still reject in sensitive workspace, got %q handled=%v", d, handled)
	}
}
