package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/session"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
)

func checkWorkspacePermission(t *testing.T, s *Service, ctx context.Context, x harness.Session, p harness.PermissionRequest, reply, want harness.PermissionDecision, offer bool) {
	t.Helper()
	calls := 0
	got, err := s.executionPermission(ctx, x.ID+"-owner", x, p, func(_ context.Context, live harness.PermissionRequest) (harness.PermissionDecision, error) {
		calls++
		if live.CanRememberWorkspace != offer {
			t.Errorf("offered workspace permission=%v, want %v", live.CanRememberWorkspace, offer)
		}
		return reply, nil
	})
	if err != nil || got != want || calls > 1 || (calls > 0) != (reply != "") {
		t.Fatalf("got %q prompts=%d error=%v, expected %q for reply %q", got, calls, err, want, reply)
	}
}

func TestWorkspacePermissionReopenAndRevoke(t *testing.T) {
	ctx := WithWorkspaceApprovals(t.Context())
	path := filepath.Join(t.TempDir(), "harness.db")
	var native *sqlite.Store
	var s *Service
	reopen := func() {
		t.Helper()
		if native != nil {
			if err := native.Close(); err != nil {
				t.Fatal(err)
			}
		}
		var err error
		native, err = sqlite.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		store, err := NewStore(ctx, native.DB())
		if err != nil {
			t.Fatal(err)
		}
		s = NewService(store, nil, "test")
		s.PermissionMode = harness.PermissionModeAuto
	}
	reopen()
	defer func() {
		if err := native.Close(); err != nil {
			t.Error(err)
		}
	}()
	x := harness.Session{ID: "one", CWD: t.TempDir(), Mode: "default", ApprovalMode: harness.ApprovalAuto, ConfigVersion: 5}
	p := harness.PermissionRequest{ID: "original", SessionID: x.ID, ToolName: "execute", TrustedBuiltin: true, ConfigVersion: 5,
		Arguments: json.RawMessage(`{"script":"private-first","secret_out":true,"secrets":{"API":"VAULT_NAME"}}`)}
	check := func(who harness.Session, req harness.PermissionRequest, reply, want harness.PermissionDecision, offer bool) {
		t.Helper()
		checkWorkspacePermission(t, s, ctx, who, req, reply, want, offer)
	}
	check(x, p, harness.AllowOnce, harness.AllowOnce, true)
	check(x, p, harness.AllowWorkspaceSecretRefresh, harness.AllowSecretRefresh, true)
	if err := s.Disconnect(ctx, "one-owner"); err != nil {
		t.Fatal(err)
	}
	x.ID, x.ConfigVersion = "two", 2
	p.ID, p.SessionID, p.ConfigVersion, p.RunID, p.ToolCallID = "next", x.ID, 2, "new-run", "new-call"
	p.Arguments = json.RawMessage(`{"secrets":{"API":"VAULT_NAME"},"script":"private-next","secret_out":true}`)
	check(x, p, "", harness.AllowSecretRefresh, false)
	reopen()
	x.ID = "three"
	check(x, p, "", harness.AllowSecretRefresh, false)
	other := x
	other.CWD = t.TempDir()
	check(other, p, harness.RejectOnce, harness.RejectOnce, true)
	changed := p
	changed.Arguments = json.RawMessage(`{"script":"private-next","secret_out":true,"secrets":{"API":"OTHER"}}`)
	check(x, changed, harness.RejectOnce, harness.RejectOnce, true)
	other = x
	other.ApprovalMode = harness.ApprovalAsk
	check(other, p, harness.RejectOnce, harness.RejectOnce, true)
	s.PermissionRules = harness.PermissionRuleSet{{Tool: "execute", Action: harness.PermissionActionAsk}}
	check(x, p, harness.RejectOnce, harness.RejectOnce, false)
	s.PermissionRules[0].Action = harness.PermissionActionDeny
	check(x, p, "", harness.RejectOnce, false)
	s.PermissionRules = nil
	checkWorkspacePermission(t, s, t.Context(), x, p, harness.RejectOnce, harness.RejectOnce, false)
	rules, err := s.RememberedPermissions(ctx)
	raw, _ := json.Marshal(rules)
	if err != nil || len(rules) != 1 || !session.SameWorkspace(rules[0].Workspace, x.CWD) || rules[0].SessionID != "" ||
		rules[0].Scope != "secret_refresh" || strings.Contains(string(raw), "VAULT_NAME") || strings.Contains(string(raw), "private-") {
		t.Fatalf("rules=%s err=%v", raw, err)
	}
	// An in-flight cache hit must not reinsert a grant after revocation.
	decision, pending, err := s.choosePermission(ctx, "three-owner", x, p, func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
		t.Fatal("unexpected prompt")
		return harness.RejectOnce, nil
	})
	if err != nil || pending != nil || decision != harness.AllowSecretRefresh {
		t.Fatalf("unexpected hit %v %v %v", decision, pending, err)
	}
	if removed, err := s.RevokePermissions(ctx, rules[0].ID); err != nil || !removed {
		t.Fatalf("remove=%v err=%v", removed, err)
	}
	if err := s.rememberPermission(ctx, pending, p, decision); err != nil {
		t.Fatal(err)
	}
	check(x, p, harness.RejectOnce, harness.RejectOnce, true)
	reopen()
	check(x, p, harness.RejectOnce, harness.RejectOnce, true)
}

func TestRememberedPermissionMetadataAndLegacyMigration(t *testing.T) {
	ctx := WithWorkspaceApprovals(t.Context())
	native, err := sqlite.Open(filepath.Join(t.TempDir(), "harness.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer native.Close()
	db := native.DB()
	_, err = db.ExecContext(ctx, `CREATE TABLE harness_workspace_approvals (
		id TEXT PRIMARY KEY, workspace TEXT NOT NULL, tool TEXT NOT NULL, scope TEXT NOT NULL,
		digest BLOB NOT NULL UNIQUE, created_at TEXT NOT NULL);
		INSERT INTO harness_workspace_approvals VALUES ('legacy','existing','execute','exact',X'AB','2024-01-01T00:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}
	open := func() *Service {
		t.Helper()
		store, err := NewStore(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		s := NewService(store, nil, "test")
		s.PermissionMode = harness.PermissionModeAuto
		return s
	}
	s := open()
	x := harness.Session{ID: "example", CWD: t.TempDir(), Mode: "default", ApprovalMode: harness.ApprovalAsk}
	p := harness.PermissionRequest{ToolName: "execute", TrustedBuiltin: true, Arguments: json.RawMessage(`{"executable":"git","args":["diff","--stat","--","private.txt"]}`)}
	checkWorkspacePermission(t, s, ctx, x, p, harness.AllowWorkspace, harness.AllowAlways, true)
	s = open()
	checkWorkspacePermission(t, s, ctx, x, p, "", harness.AllowAlways, false)
	p.Arguments = json.RawMessage(`{"executable":"git","args":["diff","--stat","--","another-private.txt"]}`)
	checkWorkspacePermission(t, s, ctx, x, p, harness.AllowAlways, harness.AllowAlways, true)
	rules, err := s.RememberedPermissions(ctx)
	if err != nil || len(rules) != 3 || rules[0].OperationKind != "git_diff_stat" || rules[0].CreatedMS <= 0 ||
		rules[1].ID != "legacy" || rules[1].OperationKind != "" || rules[1].CreatedMS != 1704067200000 ||
		rules[2].SessionID != x.ID || rules[2].OperationKind != "git_diff_stat" || rules[2].CreatedMS <= 0 {
		t.Fatalf("unexpected remembered permissions %+v, %v", rules, err)
	}
	raw, err := json.Marshal(rules)
	if err != nil || strings.Contains(string(raw), "private") || strings.Contains(string(raw), "digest") || strings.Contains(string(raw), "--stat") {
		t.Fatalf("exposed approval payload %s: %v", raw, err)
	}
}

func TestWorkspacePermissionExactMatchingAndSessionOverrides(t *testing.T) {
	ctx := WithWorkspaceApprovals(t.Context())
	s := newSessionTestService(t)
	s.PermissionMode = harness.PermissionModeAuto
	x := harness.Session{ID: "one", CWD: t.TempDir(), Mode: "default", ApprovalMode: harness.ApprovalAsk}
	p := harness.PermissionRequest{ToolName: "write_file", TrustedBuiltin: true, Arguments: json.RawMessage(`{"path":"a","content":"private"}`)}
	check := func(who harness.Session, req harness.PermissionRequest, reply, want harness.PermissionDecision, offer bool) {
		t.Helper()
		checkWorkspacePermission(t, s, ctx, who, req, reply, want, offer)
	}
	check(x, p, harness.RejectAlways, harness.RejectAlways, true)
	y := x
	y.ID = "second"
	check(y, p, harness.AllowAlways, harness.AllowAlways, true)
	s.clearDecisions("second-owner", "")
	check(y, p, harness.AllowWorkspace, harness.AllowAlways, true)
	check(x, p, "", harness.RejectAlways, false)
	s.clearDecisions("one-owner", "")
	check(x, p, "", harness.AllowAlways, false)
	y.ConfigVersion++
	check(y, p, "", harness.AllowAlways, false)
	different := p
	different.Arguments = json.RawMessage(`{"path":"a","content":"another"}`)
	check(x, different, harness.RejectOnce, harness.RejectOnce, true)
	y.ApprovalMode = harness.ApprovalAuto
	check(y, p, "", harness.AllowOnce, false)
	y = x
	y.CWD = t.TempDir()
	check(y, p, harness.RejectOnce, harness.RejectOnce, true)
	roots := &session.WorkspaceRoots{}
	roots.Replace(x.ID, []session.Directory{{Path: y.CWD}})
	checkWorkspacePermission(t, s, roots.Context(ctx), x, p, harness.RejectOnce, harness.RejectOnce, true)
	for _, change := range []func(*harness.PermissionRequest){
		func(q *harness.PermissionRequest) {
			q.TrustedBuiltin = false
			q.MCPServer, q.MCPTool = "remote", "write_file"
		},
		func(q *harness.PermissionRequest) { q.OnceOnly = true },
		func(q *harness.PermissionRequest) { q.RequiresHuman = true },
		func(q *harness.PermissionRequest) { q.ExternalACPParentID = "outer" },
		func(q *harness.PermissionRequest) { q.CredentialScope = &harness.ServiceCredentialScope{} },
	} {
		q := p
		change(&q)
		check(x, q, harness.RejectOnce, harness.RejectOnce, false)
	}
	if home, err := os.UserHomeDir(); err == nil {
		y.CWD = home
		check(y, p, harness.RejectOnce, harness.RejectOnce, false)
	}
	s.PermissionRules = harness.PermissionRuleSet{{Tool: "write_file", Action: harness.PermissionActionAsk}}
	check(x, p, harness.AllowOnce, harness.AllowOnce, false)
	s.PermissionRules[0].Action = harness.PermissionActionDeny
	check(x, p, "", harness.RejectOnce, false)
	s.PermissionRules = nil
	check(x, different, harness.AllowAlways, harness.AllowAlways, true)
	if rules, err := s.RememberedPermissions(ctx); err != nil || len(rules) != 2 || rules[0].Scope != "exact" || rules[1].SessionID != x.ID {
		t.Fatalf("mixed approvals %+v err=%v", rules, err)
	}
	if removed, err := s.RevokePermissions(ctx, ""); err != nil || !removed {
		t.Fatalf("clear=%v err=%v", removed, err)
	}
	check(x, p, harness.RejectOnce, harness.RejectOnce, true)
	check(x, different, harness.RejectOnce, harness.RejectOnce, true)
}

func TestWorkspacePermissionRejectsForgedChoicesAndStorageFailures(t *testing.T) {
	s := newSessionTestService(t)
	s.PermissionMode = harness.PermissionModeAuto
	ctx := WithWorkspaceApprovals(t.Context())
	x := harness.Session{ID: "one", CWD: t.TempDir(), ApprovalMode: harness.ApprovalAsk}
	p := harness.PermissionRequest{ToolName: "write_file", TrustedBuiltin: true, Arguments: json.RawMessage(`{"path":"a"}`), CanRememberWorkspace: true}
	forged := func(ctx context.Context, reply harness.PermissionDecision) {
		t.Helper()
		got, err := s.executionPermission(ctx, "owner", x, p, func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
			return reply, nil
		})
		if got != harness.RejectOnce || !errors.Is(err, harness.ErrPermissionDenied) {
			t.Fatalf("accepted forged choice %v, got %v err=%v", reply, got, err)
		}
	}
	forged(t.Context(), harness.AllowWorkspace)
	forged(ctx, harness.AllowWorkspaceSecretRefresh)
	x.ApprovalMode = harness.ApprovalAuto
	p.ToolName = "execute"
	p.Arguments = json.RawMessage(`{"secret_out":true,"secrets":{"AUTH":"NAME"},"script":"test"}`)
	forged(ctx, harness.AllowWorkspace)
	p.Arguments = json.RawMessage(`{"secret_out":true,"script":"test"}`)
	forged(ctx, harness.AllowWorkspaceSecretRefresh)
	p.Arguments = json.RawMessage(`{"secret_out":true,"secrets":{"AUTH":"NAME"},"script":"test"}`)
	if _, err := s.Store.db.ExecContext(ctx, `CREATE TRIGGER fail_write BEFORE INSERT ON harness_workspace_approvals BEGIN SELECT RAISE(ABORT,'fixture'); END`); err != nil {
		t.Fatal(err)
	}
	got, err := s.executionPermission(ctx, "owner", x, p, func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
		return harness.AllowWorkspaceSecretRefresh, nil
	})
	if got != harness.RejectOnce || err == nil {
		t.Fatalf("grant after failed save: %s err=%v", got, err)
	}
	if rules, err := s.RememberedPermissions(ctx); err != nil || len(rules) != 0 {
		t.Fatalf("unexpected stored grant %+v err=%v", rules, err)
	}
}

func TestInteractiveRememberedHighRisk(t *testing.T) {
	ctx := WithWorkspaceApprovals(t.Context())
	path := filepath.Join(t.TempDir(), "harness.db")
	var native *sqlite.Store
	var s *Service
	reopen := func() {
		t.Helper()
		if native != nil {
			if err := native.Close(); err != nil {
				t.Fatal(err)
			}
		}
		var err error
		native, err = sqlite.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		store, err := NewStore(ctx, native.DB())
		if err != nil {
			t.Fatal(err)
		}
		s = NewService(store, nil, "test")
		s.PermissionMode = harness.PermissionModeAuto
	}
	reopen()
	defer func() {
		if err := native.Close(); err != nil {
			t.Error(err)
		}
	}()
	x := harness.Session{ID: "a", CWD: t.TempDir(), Mode: "default", ApprovalMode: harness.ApprovalAuto}
	p := harness.PermissionRequest{ToolName: "execute", TrustedBuiltin: true, Arguments: json.RawMessage(`{"script":"Remove-Item temp.txt"}`)}
	checkWorkspacePermission(t, s, ctx, x, p, harness.AllowWorkspace, harness.AllowAlways, true)
	reopen()
	x.ID = "b"
	checkWorkspacePermission(t, s, ctx, x, p, "", harness.AllowAlways, false)
	q := p
	q.Arguments = json.RawMessage(`{"script":"Remove-Item other.txt"}`)
	checkWorkspacePermission(t, s, ctx, x, q, harness.RejectOnce, harness.RejectOnce, true)
	s.PermissionRules = harness.PermissionRuleSet{{Tool: "bash", Action: harness.PermissionActionDeny}}
	checkWorkspacePermission(t, s, ctx, x, p, "", harness.RejectOnce, false)
	s.PermissionRules = nil
	if removed, err := s.RevokePermissions(ctx, ""); err != nil || !removed {
		t.Fatal(removed, err)
	}
	checkWorkspacePermission(t, s, ctx, x, p, harness.AllowOnce, harness.AllowOnce, true)
	checkWorkspacePermission(t, s, ctx, x, p, harness.AllowAlways, harness.AllowAlways, true)
	checkWorkspacePermission(t, s, ctx, x, p, "", harness.AllowAlways, false)
}

func TestWorkspacePermissionAutomationIsolation(t *testing.T) {
	s := newSessionTestService(t)
	ctx := WithWorkspaceApprovals(t.Context())
	x := harness.Session{ID: "one", CWD: t.TempDir(), Mode: "default", ApprovalMode: harness.ApprovalAuto, SessionSelection: harness.SessionSelection{AutomationScope: "channel:wechat:binding"}}
	p := harness.PermissionRequest{ToolName: "execute", TrustedBuiltin: true, Arguments: json.RawMessage(`{"script":"Remove-Item temp.txt"}`)}
	checkWorkspacePermission(t, s, t.Context(), x, p, harness.PermissionCancelled, harness.PermissionCancelled, false)
	checkWorkspacePermission(t, s, ctx, x, p, harness.AllowWorkspace, harness.AllowAlways, true)
	x.ID = "reopened"
	checkWorkspacePermission(t, s, t.Context(), x, p, "", harness.AllowAlways, false)
	checkWorkspacePermission(t, s, context.WithValue(ctx, workspaceApprovalsKey{}, false), x, p, harness.RejectOnce, harness.RejectOnce, false)
	for _, scope := range []string{"", "channel:wechat:new", "channel:feishu:binding", "schedule:daily", "schedule:second"} {
		y := x
		y.AutomationScope = scope
		checkWorkspacePermission(t, s, ctx, y, p, harness.RejectOnce, harness.RejectOnce, true)
	}
	if removed, err := s.RevokePermissions(ctx, ""); err != nil || !removed {
		t.Fatal(removed, err)
	}
	checkWorkspacePermission(t, s, t.Context(), x, p, harness.RejectOnce, harness.RejectOnce, false)
}

func TestSecretRefreshNeverWidensAskOrHighRiskCommands(t *testing.T) {
	s := newSessionTestService(t)
	ctx := WithWorkspaceApprovals(t.Context())
	x := harness.Session{ID: "secret", CWD: t.TempDir(), Mode: "default"}
	for _, mode := range []string{harness.ApprovalAsk, harness.ApprovalAuto} {
		x.ApprovalMode = mode
		p := harness.PermissionRequest{ToolName: "execute", TrustedBuiltin: true, Arguments: json.RawMessage(`{"script":"Remove-Item old.txt","secret_out":true,"secrets":{"API":"TOKEN"}}`)}
		checkWorkspacePermission(t, s, ctx, x, p, harness.AllowWorkspaceSecretRefresh, harness.AllowSecretRefresh, true)
		checkWorkspacePermission(t, s, ctx, x, p, "", harness.AllowSecretRefresh, false)
		p.Arguments = json.RawMessage(`{"script":"Remove-Item other.txt","secret_out":true,"secrets":{"API":"TOKEN"}}`)
		checkWorkspacePermission(t, s, ctx, x, p, harness.RejectOnce, harness.RejectOnce, true)
	}
}

func TestRememberedShellGrantsIgnoreTimeoutChanges(t *testing.T) {
	s := newSessionTestService(t)
	s.PermissionMode = harness.PermissionModeAuto
	ctx := WithWorkspaceApprovals(t.Context())
	x := harness.Session{ID: "one", CWD: t.TempDir(), Mode: "default", ApprovalMode: harness.ApprovalAuto}

	// execute: AllowWorkspace with timeout_seconds=65 matches timeout_seconds=85 and omitted timeout_seconds.
	p1 := harness.PermissionRequest{ToolName: "execute", TrustedBuiltin: true, Arguments: json.RawMessage(`{"script":"./wechat-hub/verify-takeover.ps1","timeout_seconds":65}`)}
	checkWorkspacePermission(t, s, ctx, x, p1, harness.AllowWorkspace, harness.AllowAlways, true)

	p2 := p1
	p2.Arguments = json.RawMessage(`{"script":"./wechat-hub/verify-takeover.ps1","timeout_seconds":85}`)
	checkWorkspacePermission(t, s, ctx, x, p2, "", harness.AllowAlways, false)

	p3 := p1
	p3.Arguments = json.RawMessage(`{"script":"./wechat-hub/verify-takeover.ps1"}`)
	checkWorkspacePermission(t, s, ctx, x, p3, "", harness.AllowAlways, false)

	// Changing the script itself must still prompt.
	pDiff := p1
	pDiff.Arguments = json.RawMessage(`{"script":"./wechat-hub/other.ps1","timeout_seconds":65}`)
	checkWorkspacePermission(t, s, ctx, x, pDiff, harness.RejectOnce, harness.RejectOnce, true)

	// bash: AllowAlways (session) with timeout=30 matches timeout=90.
	b1 := harness.PermissionRequest{ToolName: "bash", TrustedBuiltin: true, Arguments: json.RawMessage(`{"command":"./verify.sh","timeout":30}`)}
	checkWorkspacePermission(t, s, ctx, x, b1, harness.AllowAlways, harness.AllowAlways, true)
	b2 := b1
	b2.Arguments = json.RawMessage(`{"command":"./verify.sh","timeout":90}`)
	checkWorkspacePermission(t, s, ctx, x, b2, "", harness.AllowAlways, false)
}
