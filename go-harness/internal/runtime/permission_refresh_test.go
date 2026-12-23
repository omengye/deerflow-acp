package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestPermissionRefreshScopeAndRevocation(t *testing.T) {
	s := &Service{PermissionMode: harness.PermissionModeAuto}
	x := harness.Session{ID: "chat", CWD: t.TempDir(), ConfigVersion: 2, ApprovalMode: harness.ApprovalAuto}
	p := harness.PermissionRequest{ToolName: "execute", TrustedBuiltin: true, ConfigVersion: 2,
		Arguments: json.RawMessage(`{"script":"first","secret_out":true,"secrets":{"AUTH":"TOKEN","KEY":"OTHER"}}`)}
	check := func(owner string, session harness.Session, req harness.PermissionRequest, reply, want harness.PermissionDecision, prompt bool) {
		t.Helper()
		called := false
		got, err := s.executionPermission(t.Context(), owner, session, req, func(_ context.Context, live harness.PermissionRequest) (harness.PermissionDecision, error) {
			called = true
			if !live.CanRefreshSecrets || live.OnceOnly || string(live.Arguments) != string(req.Arguments) {
				t.Error("missing scope or request arguments changed")
			}
			return reply, nil
		})
		if err != nil || got != want || called != prompt {
			t.Fatalf("decision=%s prompt=%v err=%v, want %s prompt=%v", got, called, err, want, prompt)
		}
	}
	check("owner", x, p, harness.AllowOnce, harness.AllowOnce, true)
	check("owner", x, p, harness.AllowAlways, harness.AllowOnce, true)
	check("owner", x, p, harness.AllowSecretRefresh, harness.AllowSecretRefresh, true)
	p.ToolCallID, p.RunID = "next", "next-run"
	p.Arguments = json.RawMessage(`{"script":"another","timeout_seconds":5,"secrets":{"KEY":"OTHER","AUTH":"TOKEN"},"secret_out":true}`)
	check("owner", x, p, harness.RejectOnce, harness.AllowSecretRefresh, false)
	check("other", x, p, harness.RejectOnce, harness.RejectOnce, true)
	for _, mutate := range []func(*harness.Session){
		func(y *harness.Session) { y.ID = "other" },
		func(y *harness.Session) { y.CWD = t.TempDir() },
		func(y *harness.Session) { y.ConfigVersion++ },
	} {
		y := x
		mutate(&y)
		check("owner", y, p, harness.RejectOnce, harness.RejectOnce, true)
	}
	for _, args := range []string{
		`{"script":"other","secret_out":true,"secrets":{"AUTH":"CHANGED","KEY":"OTHER"}}`,
		`{"script":"other","secret_out":true,"secrets":{"DIFFERENT":"TOKEN","KEY":"OTHER"}}`,
		`{"script":"other","secret_out":true,"secrets":{"AUTH":"TOKEN"}}`,
		`{"command":"other","secret_out":true,"secrets":{"AUTH":"TOKEN","KEY":"OTHER"}}`,
	} {
		other := p
		other.Arguments = json.RawMessage(args)
		if strings.Contains(args, `"command"`) {
			other.ToolName = "bash"
		}
		check("owner", x, other, harness.RejectOnce, harness.RejectOnce, true)
	}
	if _, fixed := s.BackgroundConfiguredPermission(x, p); fixed {
		t.Error("background inherited foreground grant")
	}
	rules, err := s.RememberedPermissions(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(rules)
	if len(rules) != 1 || rules[0].Scope != "secret_refresh" || strings.Contains(string(raw), "TOKEN") || strings.Contains(string(raw), "first") {
		t.Fatalf("unexpected remembered scope %s", raw)
	}
	if removed, err := s.RevokePermissions(t.Context(), rules[0].ID); err != nil || !removed {
		t.Fatal("revoke failed")
	}
	check("owner", x, p, harness.AllowSecretRefresh, harness.AllowSecretRefresh, true)
	s.clearDecisions("owner", "")
	check("owner", x, p, harness.RejectOnce, harness.RejectOnce, true)
}

func TestPermissionRefreshCannotOverrideRestrictions(t *testing.T) {
	s := &Service{PermissionMode: harness.PermissionModeAuto}
	x := harness.Session{ID: "chat", CWD: t.TempDir(), ApprovalMode: harness.ApprovalAuto}
	p := harness.PermissionRequest{ToolName: "execute", TrustedBuiltin: true,
		Arguments: json.RawMessage(`{"script":"first","secret_out":true,"secrets":{"AUTH":"TOKEN"}}`)}
	refresh := func(_ context.Context, _ harness.PermissionRequest) (harness.PermissionDecision, error) {
		return harness.AllowSecretRefresh, nil
	}
	if _, err := s.executionPermission(t.Context(), "owner", x, p, refresh); err != nil {
		t.Fatal(err)
	}
	forced := func(session harness.Session, req harness.PermissionRequest) {
		t.Helper()
		req.CanRefreshSecrets = true // callers cannot enable the option
		decision, err := s.executionPermission(t.Context(), "owner", session, req, func(_ context.Context, live harness.PermissionRequest) (harness.PermissionDecision, error) {
			if live.CanRefreshSecrets || !live.OnceOnly {
				t.Errorf("unexpected refresh option on %s", req.ToolName)
			}
			return harness.AllowSecretRefresh, nil
		})
		if !errors.Is(err, harness.ErrPermissionDenied) || decision != harness.RejectOnce {
			t.Fatalf("unexpected decision %s err=%v", decision, err)
		}
	}
	for _, args := range []string{
		`{"script":"first","secret_out":true}`,
		`{"script":"first","secret_out":true,"secrets":{}}`,
		`{"script":"first","secret_out":true,"secrets":{"AUTH":"TOKEN"},"credential":{}}`,
		`{"script":"first","secret_out":true,"secrets":{"AUTH":"TOKEN"},"secret_plan":{"write":["OTHER"]}}`,
		`{"script":"first","secret_out":true,"secrets":{"AUTH":"TOKEN","AUTH":"OTHER"}}`,
		`{"script":"first","secret_out":true,"secrets":{"AUTH":"TOKEN"},"secrets":{"AUTH":"OTHER"}}`,
		`{"script":"first","secret_out":true,"secrets":{"PATH":"TOKEN"}}`,
	} {
		other := p
		other.Arguments = json.RawMessage(args)
		forced(x, other)
	}
	for _, mutate := range []func(*harness.PermissionRequest){
		func(q *harness.PermissionRequest) { q.MCPServer, q.TrustedBuiltin = "fixture", false },
		func(q *harness.PermissionRequest) { q.ToolName = "skill_run" },
		func(q *harness.PermissionRequest) { q.CredentialScope = &harness.ServiceCredentialScope{} },
		func(q *harness.PermissionRequest) { q.OnceOnly = true },
		func(q *harness.PermissionRequest) { q.RequiresHuman = true },
	} {
		q := p
		mutate(&q)
		forced(x, q)
	}
	ask := x
	ask.ApprovalMode = harness.ApprovalAsk
	if d, err := s.executionPermission(t.Context(), "owner", ask, p, refresh); err != nil || d != harness.AllowSecretRefresh {
		t.Fatal(d, err)
	}
	if home, err := os.UserHomeDir(); err == nil {
		sensitive := x
		sensitive.CWD = home
		forced(sensitive, p)
	}
	s.PermissionRules = harness.PermissionRuleSet{{Action: harness.PermissionActionAsk, Tool: "execute"}}
	forced(x, p)
	s.PermissionRules[0].Action = harness.PermissionActionDeny
	if d, err := s.executionPermission(t.Context(), "owner", x, p, refresh); d != harness.RejectOnce || err != nil {
		t.Fatalf("deny ignored: %v %v", d, err)
	}
}
