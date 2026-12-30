package service_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/config"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/service"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/store"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

func compileFixtureArgs(t *testing.T) string {
	t.Helper()
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Error(err)
		return "{}"
	}
	cmd := fmt.Sprintf("$env:GOTOOLCHAIN='local'; $env:GOPROXY='off'; $env:CGO_ENABLED='0'; $env:GOCACHE=(Join-Path $PWD 'go-cache'); & '%s' test -v sum.go sum_test.go", strings.ReplaceAll(goBin, "'", "''"))
	args, _ := json.Marshal(map[string]any{"command": cmd, "timeout": 100})
	return string(args)
}

func nativeShellProfile(t *testing.T, cfg *config.Config, permission string) config.Profile {
	t.Helper()
	p := cfg.Profiles["member"]
	p.Permission = permission
	cfg.Profiles["member"] = p
	if runtime.GOOS == "windows" {
		raw, err := os.ReadFile(p.Config)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(p.Config, []byte(strings.Replace(string(raw), "local_acp:", "local_acp:\n  enable_bash: true", 1)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return p
}

// Exercise the same role on two nodes, ordinary architect work vs independent
// review, and a real local build automatically approved within the role grant.
func TestNativeTeamInheritedTools(t *testing.T) {
	cfg, st := nativeFixture(t, "ok", `  custom_agents:
    design:
      usage: team_only
      description: Build and review
      system_prompt: Work on the project
      tools: null
    empty:
      usage: team_only
      description: Context only
      system_prompt: Use the supplied context
      tools: []
    partial:
      usage: shared
      description: Read and fetch
      system_prompt: Research
      tools: [read_file, write_file, web_fetch]
      disallowed_tools: [write_file]
tools:
  - name: web_fetch
  - name: write_file
  - name: bash
sandbox:
  provider: local
  allow_host_bash: true
`)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	p := nativeShellProfile(t, cfg, config.PermissionFull)
	other, _ := nativeFixture(t, "ok", `  custom_agents:
    design:
      usage: team_only
      description: Independent policy
      system_prompt: Read only
      tools: [read_file]
    implicit:
      usage: team_only
      description: No explicit tool names
      system_prompt: Inspect the project
      tools: null
`)
	q := other.Profiles["member"]
	// Host availability alone is not an explicit grant from the team role.
	raw, err := os.ReadFile(q.Config)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(q.Config, []byte(strings.Replace(string(raw), "local_acp:", "local_acp:\n  tool_allowlist: [read_file, present_files]", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	q.Name = "second"
	cfg.Profiles[q.Name] = q
	tm, err := st.CreateTeam(ctx, "inherit", "Inherit", "Exercise role tools", []store.NewMember{
		{Name: "Architect", Profile: "member", Role: "design", Seat: "reviewer", Slot: "reviewer"},
		{Name: "Empty", Profile: "member", Role: "empty"},
		{Name: "Research", Profile: "member", Role: "partial"},
		{Name: "Other", Profile: "second", Role: "design"},
		{Name: "Material", Profile: "member", Permission: "deny"},
	})
	if err != nil {
		t.Fatal(err)
	}
	ms, err := st.Members(ctx, tm.ID)
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	for _, m := range ms {
		ids = append(ids, m.ID)
	}
	preflight := func(policy string, participants []string) map[string]store.Prepared {
		out, e := service.Preflight(ctx, cfg, ms, store.RunInput{MemberIDs: participants, Inherit: true, Policy: policy}, true)
		if e != nil {
			t.Fatal(e)
		}
		return out
	}
	out := preflight("free", ids)
	grant := func(i int) *team.Grant { return out[ids[i]].Work.RoleGrant }
	if slices.Contains(grant(0).ExtraTools, "present_files") {
		t.Fatal("unrestricted role unexpectedly inherited file publication")
	}
	if !grant(0).ContainsPath("src/file") || !grant(0).Reads() || grant(1).Reads() || grant(1).Writes() || !grant(2).Reads() || grant(2).Writes() || !grant(3).Reads() || grant(3).Writes() || grant(4).Reads() || grant(4).Writes() {
		t.Fatalf("incorrect inherited scopes: %+v %+v %+v %+v %+v", grant(0), grant(1), grant(2), grant(3), grant(4))
	}
	if out[ids[0]].Work.Effective.NodeID == out[ids[3]].Work.Effective.NodeID {
		t.Fatal("same-name role reused across nodes")
	}
	implicit := slices.Clone(ms)
	implicit[3].Role = "implicit"
	checked, err := service.Preflight(ctx, cfg, implicit, store.RunInput{MemberIDs: ids[3:4], Inherit: true, Policy: "free"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if g := checked[ids[3]].Work.RoleGrant; !g.Reads() || slices.Contains(g.ExtraTools, "present_files") {
		t.Fatalf("host allowlist leaked publication to an implicit role: %+v", g)
	}
	if pr := preflight("implementation_review", ids)[ids[0]].Work.RoleGrant; pr.Writes() || !pr.Reads() {
		t.Fatal("invalid independent review", pr)
	}
	for _, role := range []string{"", "unknown"} {
		bad := slices.Clone(ms)
		bad[0].Role = role
		if _, e := service.Preflight(ctx, cfg, bad, store.RunInput{MemberIDs: ids[:1], Inherit: true, Policy: "free"}, true); e == nil {
			t.Fatal("missing role accepted")
		}
	}
	if runtime.GOOS != "windows" {
		return
	}
	out = preflight("free", ids[:1])
	if !slices.Contains(grant(0).ExtraTools, "bash") {
		t.Fatal("missing shell")
	}
	for name, src := range map[string]string{
		"sum.go":      "package demo\nfunc sum(a,b int)int{return a+b}",
		"sum_test.go": "package demo\nimport \"testing\"\nfunc TestSum(t *testing.T){if sum(20,22)!=42{t.Fatal()}}",
	} {
		if err = os.WriteFile(filepath.Join(p.Workspace, name), []byte(src), 0600); err != nil {
			t.Fatal(err)
		}
	}
	root, err := st.Collaborate(ctx, tm.ID, "", "build", store.CollaborationRequest{MemberIDs: ids[:1], Body: "compile-inherited", Prepared: out, VerifiedRevision: tm.Revision}, cfg.GrantKey)
	if err != nil {
		t.Fatal(err)
	}
	srv := service.New(cfg, st, nil, nil)
	srv.Poll, srv.Tick, srv.PlanEvery = 50*time.Millisecond, 50*time.Millisecond, 50*time.Millisecond
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()
	defer func() { cancel(); <-done }()
	for {
		j, e := st.Job(ctx, root)
		if e != nil {
			t.Fatal(e)
		}
		if j.Status == team.StatusWaitingInput || j.ApprovalVersion != 0 {
			t.Fatalf("unexpected confirmation %.300s", j.Permission)
		}
		if team.Terminal(j.Status) || j.Status == team.StatusBlocked {
			if j.Status != team.StatusCompleted || j.Result == nil || !strings.Contains(*j.Result, "Compiler and tests completed") {
				t.Fatalf("build status %s: %s %v", j.Status, j.Error, j.Result)
			}
			t.Log("inherited bash auto-approved, go test TestSum passed")
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(80 * time.Millisecond):
		}
	}

	// Each round binds a fresh ACP member session. Only an exact, scoped
	// coordinator grant may suppress the second Auto prompt.
	for _, tc := range []struct{ key, mode, decision string }{
		{"remember", "auto", "remember_team"},
		{"reuse", "auto", ""},
		{"revoke", "auto", "allow_once"},
		{"full", "full_access", ""},
	} {
		if tc.key == "revoke" {
			if err = st.ClearApprovals(ctx, tm.ID); err != nil {
				t.Fatal(err)
			}
		}
		prepared, err := service.Preflight(ctx, cfg, ms, store.RunInput{Approval: tc.mode, MemberIDs: ids[:1], Inherit: true, Policy: "free"}, true)
		if err != nil {
			t.Fatal(err)
		}
		job, err := st.Collaborate(ctx, tm.ID, "", tc.key, store.CollaborationRequest{Approval: tc.mode, MemberIDs: ids[:1], Body: "high-risk-fixture", Prepared: prepared, VerifiedRevision: tm.Revision}, cfg.GrantKey)
		if err != nil {
			t.Fatal(err)
		}
		prompted := false
		for {
			j, e := st.Job(ctx, job)
			if e != nil {
				t.Fatal(e)
			}
			if j.Status == team.StatusWaitingInput && j.Decision == "" {
				if prompted || tc.decision == "" || !strings.Contains(j.Permission, `"risk":"high"`) || !strings.Contains(j.Permission, "remember_team") {
					t.Fatalf("%s unexpected prompt %.700s", tc.key, j.Permission)
				}
				if _, err = st.Decide(ctx, j.ID, tc.decision, j.ApprovalVersion); err != nil {
					t.Fatal(err)
				}
				prompted = true
			}
			if team.Terminal(j.Status) || j.Status == team.StatusBlocked {
				if j.Status != team.StatusCompleted || j.Result == nil || !strings.Contains(*j.Result, "Reviewed command completed") || prompted != (tc.decision != "") {
					t.Fatalf("%s: %s prompted=%v %s", tc.key, j.Status, prompted, j.Error)
				}
				t.Logf("%s: %s prompted=%v", tc.key, tc.mode, prompted)
				break
			}
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(80 * time.Millisecond):
			}
		}
	}
}

func TestNativeTeamExternalDocuments(t *testing.T) {
	cfg, st := nativeFixture(t, "ok", `  custom_agents:
    writer:
      usage: team_only
      description: Document editor
      system_prompt: Read and edit documents
      tools: null
tools:
  - name: read_file
  - name: write_file
  - name: bash
sandbox:
  provider: local
  allow_host_bash: true
`)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	p := nativeShellProfile(t, cfg, config.PermissionFull)
	tm, err := st.CreateTeam(ctx, "external-doc", "Editor", "", []store.NewMember{{Name: "Writer", Profile: p.Name, Role: "writer", Permission: config.PermissionFull}})
	if err != nil {
		t.Fatal(err)
	}
	ms, err := st.Members(ctx, tm.ID)
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{ms[0].ID}
	server := service.New(cfg, st, nil, nil)
	server.Poll, server.Tick, server.PlanEvery = 40*time.Millisecond, 40*time.Millisecond, 40*time.Millisecond
	done := make(chan error, 1)
	go func() { done <- server.Run(ctx) }()
	defer func() { cancel(); <-done }()
	dir := filepath.Join(t.TempDir(), "other documents")
	if err = os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	input := filepath.Join(dir, "source.txt")
	sensitive := filepath.Join(dir, ".env.fixture")
	for _, name := range []string{input, sensitive} {
		if err = os.WriteFile(name, []byte("peer-document-content"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		key, mode, op, decision string
		sensitive               bool
	}{
		{"read", "auto", "read_file", "", false}, {"write", "auto", "write_file", "", false}, {"command", "auto", "bash", "", false},
		{"ask", "ask", "read_file", "remember_team", false}, {"again", "ask", "read_file", "", false}, {"different", "ask", "write_file", "allow_once", false},
		{"ask-command", "ask", "bash", "remember_team", false}, {"repeat-command", "ask", "bash", "", false},
		{"changed-command", "ask", "bash", "allow_once", false},
		{"sensitive", "auto", "read_file", "allow_once", true}, {"command-sensitive", "auto", "bash", "allow_once", true},
		{"full-read", "full_access", "read_file", "", false}, {"full-write", "full_access", "write_file", "", false}, {"full-command", "full_access", "bash", "", true},
	} {
		// The desktop fixture maps bash to host PowerShell on Windows only.
		// Other hosts need an explicitly configured script provider.
		if tc.op == "bash" && runtime.GOOS != "windows" {
			continue
		}
		src := input
		if tc.sensitive {
			src = sensitive
		}
		target := filepath.Join(dir, tc.key+".txt")
		args := map[string]string{"path": src}
		switch tc.op {
		case "write_file":
			args = map[string]string{"path": target, "content": "document-write"}
		case "bash":
			if tc.key == "repeat-command" {
				target = filepath.Join(dir, "ask-command.txt")
				if err := os.WriteFile(target, []byte("changed since approval"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			script := fmt.Sprintf("Get-Content -LiteralPath '%s'; Set-Content -LiteralPath '%s' -Value 'document-write'", strings.ReplaceAll(src, "'", "''"), strings.ReplaceAll(target, "'", "''"))
			args = map[string]string{"command": script}
		}
		raw, _ := json.Marshal(map[string]any{"tool": tc.op, "args": args})
		prep, err := service.Preflight(ctx, cfg, ms, store.RunInput{Approval: tc.mode, MemberIDs: ids, Inherit: true, Policy: "free"}, true)
		if err != nil {
			t.Fatal(err)
		}
		id, err := st.Collaborate(ctx, tm.ID, "", tc.key, store.CollaborationRequest{Approval: tc.mode, MemberIDs: ids, Body: "document-fixture:" + string(raw), Prepared: prep, VerifiedRevision: tm.Revision}, cfg.GrantKey)
		if err != nil {
			t.Fatal(err)
		}
		prompted := false
		for {
			job, err := st.Job(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if job.Status == team.StatusWaitingInput && job.Decision == "" {
				if prompted || tc.decision == "" {
					t.Fatalf("%s: unexpected confirmation: %.160s", tc.key, job.Permission)
				}
				if _, err = st.Decide(ctx, job.ID, tc.decision, job.ApprovalVersion); err != nil {
					t.Fatal(err)
				}
				prompted = true
			}
			if team.Terminal(job.Status) || job.Status == team.StatusBlocked {
				if job.Status != team.StatusCompleted || job.Result == nil || !strings.Contains(*job.Result, "document completed") || prompted != (tc.decision != "") {
					t.Fatalf("%s prompted=%v status=%s error=%v", tc.key, prompted, job.Status, job.Error)
				}
				if tc.op != "read_file" {
					b, err := os.ReadFile(target)
					if err != nil || strings.TrimSpace(string(b)) != "document-write" {
						t.Fatalf("%s: missing external write %v", tc.key, err)
					}
				}
				break
			}
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(50 * time.Millisecond):
			}
		}
	}
}
