package store

import (
	"testing"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/acp"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

func permissionFixture() (Scope, team.Job, *acp.PermissionRequest) {
	job := team.Job{TeamID: "team", MemberID: "dev", SessionID: "session", ScopeID: "scope", RunID: "run", ToolKey: "node"}
	scope := Scope{
		Kind: "work", Ceiling: "full_access", Connection: job.ToolKey,
		Member:  team.Member{ID: job.MemberID, TeamID: job.TeamID, Seat: "worker"},
		Grant:   team.Grant{MemberID: job.MemberID, WriteFiles: []string{"docs/plan.md"}},
		Binding: acp.Binding{Valid: true, Scope: job.ScopeID, SessionID: job.SessionID, ID: "binding", Version: 1, Resource: "resource"},
	}
	req := &acp.PermissionRequest{SessionID: job.SessionID}
	m := &req.Meta.DeerFlow
	m.BindingID, m.ConfigVersion, m.ResourceIdentity = scope.Binding.ID, scope.Binding.Version, scope.Binding.Resource
	m.ToolCallID, m.ApprovalID, m.ArgumentsDigest, m.ExecutionRunID = "call", "approval", "args", job.RunID
	return scope, job, req
}

func TestAutoRequiresLiveTeamGrants(t *testing.T) {
	for _, op := range []string{"execute", "bash", "present_files"} {
		t.Run(op, func(t *testing.T) {
			scope, job, req := permissionFixture()
			scope.Ceiling = "auto"
			m := &req.Meta.DeerFlow
			m.TrustedBuiltin, m.Operation, m.Risk = true, op, "low"
			check := func(want string) {
				t.Helper()
				if got := authorization(scope, job, req); got != want {
					t.Fatalf("got %s, want %s", got, want)
				}
			}
			check("deny")
			scope.Grant.ExtraTools = []string{op}
			check("allow_once")
			m.Risk = "high"
			check("ask")
			m.ReviewDecision = "DENY"
			check("deny")
			m.ReviewDecision = "ALLOW"
			check("allow_once")
			m.RequiresHuman = true
			check("ask")
			m.RequiresHuman = false
			scope.Ceiling = "ask"
			check("ask")
			scope.Ceiling = "deny"
			check("deny")
			scope.Ceiling = "auto"
			scope.Purpose, scope.Binding.Effective.Purpose = "review", "review"
			check("deny")
			scope.Purpose, scope.Binding.Effective.Purpose = "work", "work"
			m.ResourceIdentity = "other-workspace"
			check("deny")
			m.ResourceIdentity = scope.Binding.Resource
			m.TrustedBuiltin, m.MCPServer, m.MCPTool = false, "external", op
			check("deny")
			m.TrustedBuiltin, m.MCPServer, m.MCPTool = true, "", ""
			if op == "present_files" {
				scope.Grant.ReadWorkspace = new(false)
				check("deny")
				scope.Grant.ReadWorkspace = new(true)
				m.ExternalDocumentRead = true
				check("deny")
				m.ExternalDocumentRead = false
			}
			scope.Grant.ExtraTools = nil
			check("deny")
		})
	}
}

func TestAutomaticApprovalRequiresAnEligibleScopedOperation(t *testing.T) {
	scope, job, req := permissionFixture()
	m := &req.Meta.DeerFlow
	m.TrustedBuiltin, m.Operation, m.NormalizedTarget, m.ExpectedFileVersion = true, "write_file", "docs/plan.md", "v"
	check := func(want string) {
		t.Helper()
		if got := authorization(scope, job, req); got != want {
			t.Fatalf("got %s, want %s", got, want)
		}
	}
	check("allow_once")
	m.Risk = "high"
	check("allow_once")
	scope.Ceiling = "auto"
	check("ask")
	m.ReviewDecision = "ALLOW"
	check("allow_once")
	m.NormalizedTarget = "docs/outside.md"
	check("deny")
	m.NormalizedTarget = "docs/plan.md"
	m.RequiresHuman = true
	check("ask")
	m.RequiresHuman = false
	scope.Ceiling = "ask"
	check("ask")
	scope.Ceiling = "auto"
	m.ReviewDecision = "DENY"
	check("deny")
	m.ReviewDecision = "ASK"
	check("ask")
	m.ReviewDecision = ""
	m.Risk = ""
	check("ask")
	m.Risk = "low"
	check("allow_once")
	m.Operation = "read_file"
	check("allow_once")
	scope.Ceiling = "ask"
	check("ask")
	scope.Ceiling = "full_access"
	m.Operation = "write_file"
	m.RequiresHuman = true
	check("ask")
	m.NormalizedTarget = "docs/other.md"
	check("deny")
	m.RequiresHuman = false
	check("deny")
	m.NormalizedTarget = "docs/plan.md"
	scope.Member.Seat = "reviewer"
	check("deny")
	scope.Purpose = "work"
	scope.Binding.Effective.Purpose = "work"
	check("allow_once")
	for _, step := range []string{"review", "fact_check"} {
		scope.Purpose = step
		scope.Binding.Effective.Purpose = step
		check("deny")
	}
	scope.Purpose = ""
	scope.Binding.Effective.Purpose = ""
	scope.Member.Seat = "worker"
	m.Operation = "web_search"
	check("deny")
	m.Operation = "write_file"
	scope.Grant.WriteFiles = nil
	check("deny")

	// A scoped member cannot use the external-document flag to escape a
	// narrower grant, even through an explicitly available shell.
	m.NormalizedTarget = "/elsewhere/report.txt"
	m.ExternalDocumentWrite = true
	scope.Grant.WriteDirectories = []string{"docs"}
	check("deny")
	scope.Grant.ExtraTools = []string{"bash"}
	m.Operation = "bash"
	check("deny")
	scope.Grant.WriteDirectories = []string{"."}
	check("allow_once")
	m.Operation = "write_file"
	check("allow_once")
	for _, target := range []string{"", ".", "../file.txt", "file.txt", "/foo/../file.txt", "D:/foo/../file.txt", `\\host\file.txt`, `D:\folder\file.txt:stream`} {
		m.NormalizedTarget = target
		check("deny")
	}
	m.NormalizedTarget = `D:\folder\file.txt`
	check("allow_once")
	scope.Member.Seat = "reviewer"
	check("deny")
	scope.Member.Seat = "worker"
	m.ExternalDocumentWrite = false
	m.ExternalDocumentRead = true
	m.Operation = "read_file"
	scope.Ceiling = "deny"
	check("deny")
	scope.Ceiling = "full_access"
	m.ExternalDocumentRead = false
	m.Operation = "write_file"
	scope.Grant.ExtraTools = nil

	// The inherited workspace covers valid file paths only. It does
	// not change the policy ceiling, role, version or tool requirements.
	scope.Grant.WriteDirectories = []string{"."}
	for _, path := range []string{"README.md", "src/nested/main.go"} {
		m.NormalizedTarget = path
		check("allow_once")
	}
	for _, path := range []string{"", ".", "/elsewhere", "../outside", "src/../outside", "C:/other", "dir\\file"} {
		m.NormalizedTarget = path
		check("deny")
	}
	m.NormalizedTarget = "src/nested/main.go"
	for _, limit := range []string{"deny", "ask", "full_access"} {
		scope.Ceiling = limit
		if limit == "full_access" {
			check("allow_once")
		} else {
			check(limit)
		}
	}
	m.RequiresHuman = true
	check("ask")
	m.RequiresHuman = false
	m.ExpectedFileVersion = ""
	check("deny")
	m.ExpectedFileVersion = "v"
	scope.Member.Seat = "reviewer"
	check("deny")
	scope.Member.Seat = "worker"
	for _, op := range []string{"web_search", "web_fetch", "bash", "delete_path"} {
		m.Operation = op
		check("deny")
	}
	m.TrustedBuiltin, m.MCPServer, m.MCPTool = false, "reports", "publish"
	check("deny")
	scope.Grant.MCPServers = []string{"reports"}
	check("allow_once")
	m.MCPServer = "spoof"
	check("deny")
}
