package hosttools

import (
	"context"
	"errors"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/hosttool"
	"github.com/omengye/deerflow-acp/go-harness/internal/toolidentity"
)

type roleSkillRunner struct {
	toolidentity.Native
	prepared, executed int
}

func (*roleSkillRunner) Info(context.Context) (*hosttool.Spec, error) {
	return &hosttool.Spec{Name: "skill_run", Description: "fixture"}, nil
}
func (f *roleSkillRunner) PrepareToolArguments(_ context.Context, raw string) (string, error) {
	f.prepared++
	return raw, nil
}
func (f *roleSkillRunner) Run(context.Context, string) (string, error) {
	f.executed++
	return "ok", nil
}

func TestSkillRunDelegatedAuthorization(t *testing.T) {
	for _, mode := range []string{"deny-once", "untrusted", "missing-policy", "missing-execute", "missing-run", "hidden-skill", "read-only"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			tool := &roleSkillRunner{Native: toolidentity.Builtin("skill_run")}
			role := &harness.ToolPolicy{Allowlist: []string{"skill_run", "execute"}}
			req := harness.RunRequest{RunID: "run", Session: harness.Session{ID: "session", CWD: t.TempDir(), ApprovalMode: harness.ApprovalAsk}, RoleTools: role, RoleSkills: []string{"research"}}
			switch mode {
			case "untrusted":
				tool = &roleSkillRunner{}
			case "missing-policy":
				req.RoleTools = nil
			case "missing-execute":
				role.Allowlist = []string{"skill_run"}
			case "missing-run":
				role.Allowlist = []string{"execute"}
			case "hidden-skill":
				req.RoleSkills = []string{"other"}
			case "read-only":
				req.Session.Mode = "plan"
			}
			offered := 0
			s, err := New(ctx, Config{Request: req, Delegated: true, ForegroundRole: true, Tools: []hosttool.Tool{tool}, PermissionMode: harness.PermissionModeAsk, Permission: func(_ context.Context, p harness.PermissionRequest) (harness.PermissionDecision, error) {
				offered++
				if !p.TrustedBuiltin || !p.OnceOnly || !p.RequiresHuman || p.ToolName != "skill_run" || p.ToolCallID != "call" {
					t.Errorf("unbound approval %+v", p)
				}
				return harness.RejectOnce, nil
			}})
			if err != nil {
				t.Fatal(err)
			}
			if mode == "deny-once" {
				events, result := runWithGuard(t, s, "skill_run", map[string]any{"name": "research"})
				if offered != 1 || tool.prepared != 1 || tool.executed != 0 || result == nil {
					t.Fatalf("approval %d prepared %d dispatched %d events %v result %v", offered, tool.prepared, tool.executed, events, result)
				}
				return
			}
			_, err = s.Prepare(ctx, harness.PermissionRequest{RunID: "run", SessionID: "session", ToolCallID: "call", ToolName: "skill_run", TrustedBuiltin: true, Arguments: []byte(`{"name":"research"}`)})
			if !errors.Is(err, harness.ErrPermissionDenied) || tool.prepared != 0 || tool.executed != 0 || offered != 0 {
				t.Fatalf("unauthorized request reached tool %+v approvals %d err %v", tool, offered, err)
			}
		})
	}
}
