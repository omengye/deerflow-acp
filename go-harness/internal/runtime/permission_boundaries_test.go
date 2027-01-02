package runtime

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	pr "github.com/omengye/deerflow-acp/go-harness/internal/permissionreview"
)

func TestBotChannelExecutionConfigIsPinned(t *testing.T) {
	current := harness.Session{ID: "topic", CWD: t.TempDir(), Model: "fixture", Mode: "agent", ApprovalMode: harness.ApprovalFullAccess, ConfigVersion: 3}
	pinned := current
	policy := harness.BotChannelPolicy{SessionApproval: current.ApprovalMode, Ceiling: harness.ApprovalAsk, Scope: "channel:fixture:binding"}
	if !applyBotChannelPolicy(&pinned, &policy) || !matchesExecutionConfig(current, pinned) || pinned.ApprovalMode != harness.ApprovalAsk {
		t.Fatal("valid restricted run rejected")
	}
	for name, change := range map[string]func(*harness.Session){
		"same effective approval after downgrade": func(x *harness.Session) { x.ApprovalMode = harness.ApprovalAuto },
		"config version": func(x *harness.Session) { x.ConfigVersion++ },
		"workspace":      func(x *harness.Session) { x.CWD = filepath.Join(x.CWD, "another") },
		"model":          func(x *harness.Session) { x.Model = "changed" },
		"team":           func(x *harness.Session) { x.Team = &harness.TeamBinding{} },
		"automation":     func(x *harness.Session) { x.AutomationScope = "task:other" },
		"read only":      func(x *harness.Session) { x.ReadOnly = true },
	} {
		changed := current
		change(&changed)
		if matchesExecutionConfig(changed, pinned) {
			t.Errorf("ignored %s", name)
		}
	}
	invalid := pinned
	invalid.ApprovalMode = harness.ApprovalAuto
	if matchesExecutionConfig(current, invalid) {
		t.Fatal("accepted mode above channel ceiling")
	}
	invalid = pinned
	invalid.DesktopAuto = true
	if matchesExecutionConfig(current, invalid) {
		t.Fatal("channel acquired desktop privileges")
	}
	ctx := WithBotChannelApproval(t.Context(), harness.ApprovalAsk, policy.Scope)
	nested := WithApprovalCeiling(ctx, harness.ApprovalFullAccess).Value(approvalCeilingKey{}).(harness.BotChannelPolicy)
	if nested.Ceiling != policy.Ceiling || nested.Scope != policy.Scope {
		t.Fatal(nested)
	}
}

func TestBotChannelBackgroundInheritsCeilingAndRevocation(t *testing.T) {
	f := newBackgroundHostFixture(t)
	parent := &f.spec.Parent
	const scope = "channel:fixture:binding"
	if !applyBotChannelPolicy(parent, &harness.BotChannelPolicy{SessionApproval: parent.ApprovalMode, Ceiling: harness.ApprovalAsk, Scope: scope}) {
		t.Fatal("could not pin Bot policy")
	}
	contract, err := f.spec.Contract()
	if err != nil {
		t.Fatal(err)
	}
	f.binding.ExecutionContract = contract
	f.scope.Binding = f.binding
	revoked := false
	f.store.CheckAutomationTx = func(ctx context.Context, tx *sql.Tx, x harness.Session) error {
		if x.ID != parent.ID || x.PermissionScope() != scope || x.ApprovalMode != harness.ApprovalAsk || x.DesktopAuto {
			t.Fatal("invalid parent authority", x)
		}
		if revoked {
			return harness.ErrPermissionDenied
		}
		return nil
	}
	if err := f.create(); err != nil {
		t.Fatal(err)
	}
	child, spec, err := f.host.Load(t.Context(), f.binding)
	if err != nil || child.Session.ApprovalMode != harness.ApprovalAsk || spec.Parent.PermissionScope() != scope {
		t.Fatal(err, child.Session, spec.Parent)
	}
	f.start(t)
	if err := f.begin(f.scope); err != nil {
		t.Fatal(err)
	}
	check := func() error {
		return withExecutionTransaction(t.Context(), f.store, func(tx *sql.Tx) error {
			return f.host.CheckAttemptPolicyTx(t.Context(), tx, f.scope)
		})
	}
	if err := check(); err != nil {
		t.Fatal(err)
	}
	revoked = true
	if err := check(); !errors.Is(err, harness.ErrPermissionDenied) {
		t.Fatal("revoked Bot channel can still dispatch", err)
	}
}

func TestTeamScriptReviewScope(t *testing.T) {
	b := harness.TeamBinding{BindingID: "binding", ResourceIdentity: "node", ExecutionKind: "work", PermissionCeiling: harness.ApprovalAuto, ReadWorkspace: true, ReadFile: true, ExtraTools: []string{"execute", "bash"}}
	x := harness.Session{CWD: t.TempDir(), ApprovalMode: harness.ApprovalTeamTools}
	x.Team = &b
	p := harness.PermissionRequest{ToolName: "execute", TrustedBuiltin: true}
	check := func(t *testing.T, x harness.Session, p harness.PermissionRequest, role string, want bool) {
		t.Helper()
		var v PermissionReviews
		got, err := v.allowDirectScriptRead(t.Context(), harness.RunRequest{Session: x}, p, reviewSource(x), role)
		if err != nil || got != want {
			t.Errorf("read = %v, want %v, err %v", got, want, err)
		}
	}
	check(t, x, p, "", true)
	check(t, x, p, "delegated", false)
	check(t, x, harness.PermissionRequest{ToolName: "bash", TrustedBuiltin: true}, "", true)
	check(t, x, harness.PermissionRequest{ToolName: "execute", MCPServer: "external", TrustedBuiltin: true}, "", false)
	check(t, x, harness.PermissionRequest{ToolName: "execute", ExternalACPParentID: "external", TrustedBuiltin: true}, "", false)
	check(t, x, harness.PermissionRequest{ToolName: "execute"}, "", false)
	skill := harness.PermissionRequest{ToolName: "skill_run", TrustedBuiltin: true}
	check(t, x, skill, "", false)
	worker := b
	worker.ExtraTools = []string{"execute", "skill_run", "read_skill_file"}
	member := x
	member.Team = &worker
	check(t, member, skill, "", true)
	check(t, member, skill, "delegated", false)
	worker.ReadFile = false
	check(t, member, skill, "", false)
	for name, change := range map[string]func(*harness.TeamBinding){
		"unbound":      func(b *harness.TeamBinding) { b.BindingID = "" },
		"no resource":  func(b *harness.TeamBinding) { b.ResourceIdentity = "" },
		"coordinator":  func(b *harness.TeamBinding) { b.ExecutionKind = "coordinate" },
		"reviewer":     func(b *harness.TeamBinding) { b.Seat = "reviewer" },
		"fact check":   func(b *harness.TeamBinding) { b.StepPurpose = "fact_check" },
		"ask":          func(b *harness.TeamBinding) { b.PermissionCeiling = harness.ApprovalAsk },
		"full":         func(b *harness.TeamBinding) { b.PermissionCeiling = harness.ApprovalFullAccess },
		"no workspace": func(b *harness.TeamBinding) { b.ReadWorkspace = false },
		"list only":    func(b *harness.TeamBinding) { b.ReadFile = false },
		"no execute":   func(b *harness.TeamBinding) { b.ExtraTools = []string{"bash"} },
	} {
		t.Run(name, func(t *testing.T) {
			other, member := x, b
			change(&member)
			other.Team = &member
			check(t, other, p, "", false)
		})
	}
}

func TestSkillEvidenceRequiresMatchingRead(t *testing.T) {
	s, req := newReviewRun(t, "check a packaged script")
	ctx := t.Context()
	v := NewPermissionReviews(s.Store, nil)
	ref := harness.SkillRef{SourceID: "project", SourceIdentity: pr.Digest("project"), Name: "demo", Version: pr.Digest("snapshot")}
	f := harness.SkillFileInfo{Path: "main.py", Bytes: 4, Hash: pr.Digest("pass")}
	if v.skillReadAllowed(ctx, req, "", nil, false, ref, f) {
		t.Error("missing receipt allowed")
	}
	_, err := s.Store.db.ExecContext(ctx, `INSERT INTO harness_skill_reads(run_id,session_id,root_id,attempt_id,role_id,source_id,source_key,scope,name,version,path,file_hash,bytes,kind,observed_at)
	VALUES(?,?,?,'attempt','',?,?,'workspace',?,?,?,?,?,'support_read',?)`, req.RunID, req.Session.ID, req.RunID, ref.SourceID, ref.SourceIdentity, ref.Name, ref.Version, f.Path, f.Hash, f.Bytes, timestamp())
	if err != nil {
		t.Fatal(err)
	}
	if !v.skillReadAllowed(ctx, req, "", nil, false, ref, f) {
		t.Error("valid read ignored")
	}
	other := ref
	other.Version = pr.Digest("different")
	changed := f
	changed.Hash = pr.Digest("different")
	another := req
	another.RunID = NewID()
	rules := harness.PermissionRuleSet{{Tool: "read_skill_file", Action: harness.PermissionActionDeny}}
	if v.skillReadAllowed(ctx, req, "", nil, false, other, f) || v.skillReadAllowed(ctx, req, "", nil, false, ref, changed) ||
		v.skillReadAllowed(ctx, req, "another", nil, false, ref, f) || v.skillReadAllowed(ctx, another, "", nil, false, ref, f) ||
		v.skillReadAllowed(ctx, req, "", rules, false, ref, f) {
		t.Error("read evidence was reused outside its scope")
	}
}

func TestTeamScriptAppendDoesNotAuthorizeUnknownContents(t *testing.T) {
	s, req := newReviewRun(t, "Append a comment")
	ctx := t.Context()
	const path = "existing.ps1"
	for _, event := range []harness.RunEvent{
		{Kind: "tool_start", Status: "pending", Arguments: json.RawMessage(`{"path":"existing.ps1","content":"# note","append":true}`)},
		{Kind: "tool_execute", Status: "in_progress"},
		{Kind: "tool_end", Status: "completed", Receipt: &harness.ToolReceipt{EditVersion: pr.Digest("Write-Output 'private'\n# note")}},
	} {
		event.SessionID, event.RunID, event.ToolCallID, event.ToolName = req.Session.ID, req.RunID, "append", "write_file"
		if _, err := s.Store.Append(ctx, event); err != nil {
			t.Fatal(err)
		}
	}
	reviewer := NewPermissionReviews(s.Store, nil)
	versions, err := reviewer.scriptVersions(ctx, req, map[string]string{path: pr.Digest("# note")})
	if err != nil || versions[path] != "" {
		t.Fatal("append exposed the pre-existing file", versions, err)
	}
}

func TestAutoScriptEvidenceRespectsFileRules(t *testing.T) {
	for _, source := range []string{"desktop", "team"} {
		t.Run(source, func(t *testing.T) {
			s, req := newReviewRun(t, "Check the workspace scripts")
			x := &req.Session
			ctx := context.WithValue(WithWorkspaceApprovals(t.Context()), desktopAutoRunKey{}, req.RunID)
			if source == "team" {
				x.ApprovalMode = harness.ApprovalTeamTools
				x.Team = &harness.TeamBinding{BindingID: "binding", ResourceIdentity: "node", ExecutionKind: "work", PermissionCeiling: harness.ApprovalAuto, ReadWorkspace: true, ReadFile: true, ExtraTools: []string{"execute"}}
			}
			for file, body := range map[string]string{"build.ps1": ". ./inner.ps1\n", "inner.ps1": "Write-Output 'restricted'\n", "main.rs": "fn main() {}\n"} {
				if err := os.WriteFile(filepath.Join(x.CWD, file), []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
			}
			s.Reviews = NewPermissionReviews(s.Store, &pr.Reviewer{Model: "fixture", Generate: func(context.Context, []byte) (string, harness.Usage, error) {
				t.Error("restricted file reached reviewer")
				return "", harness.Usage{}, nil
			}})
			for file, command := range map[string]string{"build.ps1": ". ./build.ps1", "inner.ps1": ". ./build.ps1", "main.rs": "rustc main.rs -o result.exe"} {
				for _, action := range []harness.PermissionAction{harness.PermissionActionDeny, harness.PermissionActionAsk} {
					p := durablePermission(req)
					p.ID, p.ToolCallID = NewID(), NewID()
					p.TrustedBuiltin, p.ToolName = true, "execute"
					p.Arguments, _ = json.Marshal(map[string]string{"script": command})
					rules := harness.PermissionRuleSet{{Tool: "read_file", Action: action, PathPattern: file}}
					if d, err := s.Reviews.review(ctx, req, p, source, "", rules); err != nil || d != pr.Ask {
						t.Errorf("%s %s: %s %v", file, action, d, err)
					}
				}
			}
		})
	}
}
