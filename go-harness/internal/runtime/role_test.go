package runtime

import (
	"context"
	"database/sql"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"testing"
)

func TestTeamB09E08SelectionStorageAndPersonalCapture(t *testing.T) {
	ctx := context.Background()
	s := newSessionTestService(t)
	var inputs, results int
	s.Store.CaptureMemoryInput = func(context.Context, *sql.Tx, harness.RunRequest, int64, []byte) error { inputs++; return nil }
	s.Store.CaptureSkillOracle = func(context.Context, *sql.Tx, string) error { results++; return nil }
	for _, kind := range []string{"work", "tools", "coordinate", "personal"} {
		x, err := s.NewSession(ctx, "owner", t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if kind != "personal" {
			x.Team = &harness.TeamBinding{ScopeID: kind, ExecutionKind: kind, BindingID: "bound-" + kind}
			x.ApprovalMode = harness.ApprovalTeam
			if kind == "tools" {
				x.ApprovalMode = harness.ApprovalTeamTools
			}
			x.Role = "reviewer"
			x.RoleRevision = "r"
			x.ConfigVersion++
			if err := s.Store.SaveConfig(ctx, x); err != nil {
				t.Fatal(err)
			}
			if _, err := s.SetConfigOption(ctx, "owner", x.ID, "approval", harness.ApprovalAllowAlways); err == nil {
				t.Fatal("mutated binding")
			}
			if err := s.SetMode(ctx, "owner", x.ID, "plan"); err == nil {
				t.Fatal("changed mode")
			}
		}
		got, err := s.Store.Session(ctx, x.ID)
		if err != nil || executionConfigDigest(got) != executionConfigDigest(x) {
			t.Fatalf("roundtrip %v %v", got, err)
		}
		req := harness.RunRequest{Session: got, RunID: kind, InputID: kind + "-input", Input: []harness.Content{{Type: "text", Text: "task"}}}
		if err = s.Store.BeginRun(ctx, req); err != nil {
			t.Fatal(err)
		}
		if err = s.Store.Finish(ctx, kind, "end_turn", nil); err != nil {
			t.Fatal(err)
		}
		if kind != "personal" && (inputs != 0 || results != 0) {
			t.Fatal("personal capture invoked")
		}
	}
	if inputs != 1 || results != 1 {
		t.Fatalf("personal control: %d %d", inputs, results)
	}
}

type boundPolicyEngine struct {
	harness.Engine
	tools, skills string
}

func (e boundPolicyEngine) SessionRoles(bool) []harness.RoleInfo { return nil }
func (e boundPolicyEngine) ResolveSession(x harness.Session) (harness.Session, error) {
	b := *x.Team
	b.ToolPolicyDigest, b.SkillPolicyDigest = e.tools, e.skills
	x.Team = &b
	return x, nil
}

func TestTeamExistingBindingCannotAcquireNewHostTools(t *testing.T) {
	x := harness.Session{}
	x.Team = &harness.TeamBinding{BindingID: "bound", ToolPolicyDigest: "tools", SkillPolicyDigest: "skills"}
	s := &Service{Engine: boundPolicyEngine{tools: "tools", skills: "skills"}}
	if !s.TeamBindingValid(x) {
		t.Fatal("unchanged binding lost")
	}
	for _, engine := range []boundPolicyEngine{{tools: "expanded", skills: "skills"}, {tools: "tools", skills: "expanded"}} {
		s.Engine = engine
		if s.TeamBindingValid(x) {
			t.Fatal("policy change preserved a stale binding")
		}
	}
}
