package runtime

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestTeamTargetWorkspaceAndRestrictedDirectory(t *testing.T) {
	x := harness.Session{CWD: t.TempDir()}
	x.Team = &harness.TeamBinding{
		Seat: "worker", WriteDirectories: []string{"."},
	}
	check := func(t *testing.T, path string, allowed bool) {
		t.Helper()
		input, err := json.Marshal(map[string]string{"path": path, "expected_version": "v1"})
		if err != nil {
			t.Fatal(err)
		}
		target, version, err := TeamTarget(x, harness.PermissionRequest{ToolName: "write_file", Arguments: input})
		if allowed && (err != nil || target != path || version != "v1") || !allowed && !errors.Is(err, harness.ErrPermissionDenied) {
			t.Fatalf("%q allowed=%v: got %q, %q, %v", path, allowed, target, version, err)
		}
	}
	check(t, "README.md", true)
	check(t, "docs/nested/report.md", true)
	for _, p := range []string{"", ".", "../outside", "nested/../../file", "/outside", "D:/outside", "nested\\file"} {
		check(t, p, false)
	}
	t.Run("linked directory", func(t *testing.T) {
		if err := os.Symlink(t.TempDir(), filepath.Join(x.CWD, "link")); err != nil {
			t.Skipf("cannot create a directory symlink here: %v", err)
		}
		check(t, "link/outside.md", false)
	})
	x.Team.WriteDirectories = []string{"docs"}
	check(t, "docs/nested/report.md", true)
	check(t, "docs-other/report.md", false)
	check(t, "README.md", false)
	x.Team.WriteDirectories = []string{"."}
	x.Team.Seat = "reviewer"
	check(t, "README.md", false)
}

func TestTeamTargetExternalDocument(t *testing.T) {
	x := harness.Session{CWD: t.TempDir()}
	x.Team = &harness.TeamBinding{
		BindingID: "bound", ResourceIdentity: "node", ExecutionKind: "work", WriteDirectories: []string{"."},
	}
	doc := filepath.Join(t.TempDir(), "other.md")
	check := func(path string, trusted, allowed bool) {
		t.Helper()
		raw, _ := json.Marshal(map[string]string{"path": path})
		target, version, err := TeamTarget(x, harness.PermissionRequest{TrustedBuiltin: trusted, ToolName: "write_file", Arguments: raw})
		if allowed && (err != nil || target != path || version != "absent") || !allowed && !errors.Is(err, harness.ErrPermissionDenied) {
			t.Fatalf("%q allowed=%v: %q, %q, %v", path, allowed, target, version, err)
		}
	}
	check(doc, true, true)
	check(doc, false, false)
	for _, path := range []string{"../outside", doc + "/../other", doc + ":stream", "//server/shared/file"} {
		check(path, true, false)
	}
	x.Team.WriteDirectories = []string{"docs"}
	check(doc, true, false)
}

type roleScopeEngine struct {
	harness.Engine
	policy harness.ToolPolicy
	skills bool
}

func (e roleScopeEngine) TeamRolePolicy(string) (harness.ToolPolicy, bool, error) {
	return e.policy, e.skills, nil
}

func TestTeamInheritedGrantGuards(t *testing.T) {
	engine := roleScopeEngine{skills: true}
	s := &Service{
		TeamTools:     []string{"read_file", "write_file", "bash", "skill", "skill_run", "task", "move_path", "delete_path", "present_files"},
		TeamWebStatus: func() map[string]string { return map[string]string{"web_search": "ready", "web_fetch": "disabled"} },
	}
	base := TeamSelection{Role: "architect", Kind: "work", Permission: "full_access", Seat: "worker", MCPServers: []string{"docs"}}
	resolve := func(in TeamSelection) TeamSelection {
		t.Helper()
		s.Engine = engine
		if err := s.inheritRole(&in); err != nil {
			t.Fatal(err)
		}
		return in
	}
	work := resolve(base)
	if !*work.Read || !slices.Equal(work.Directories, []string{"."}) || !slices.Equal(work.Extra, []string{"bash", "skill", "skill_run"}) || !slices.Equal(work.Web, []string{"web_search"}) || !slices.Equal(work.MCPServers, []string{"docs"}) {
		t.Fatal(work)
	}
	rev := base
	rev.Seat = "reviewer"
	review := resolve(rev)
	if !*review.Read || len(review.Web) != 1 || len(review.Directories)+len(review.Extra)+len(review.MCPServers) != 0 {
		t.Fatal(review)
	}
	engine.skills = false
	if scope := resolve(base); !slices.Equal(scope.Extra, []string{"bash"}) {
		t.Fatal(scope)
	}
	engine.policy.Allowlist = []string{}
	empty := resolve(base)
	if *empty.Read || len(empty.Directories)+len(empty.Web)+len(empty.Extra)+len(empty.MCPServers) > 0 {
		t.Fatal(empty)
	}
	engine.policy.Allowlist = []string{"present_files"}
	if len(resolve(base).Extra) != 0 {
		t.Fatal("presentation without read access")
	}
	engine.policy.Allowlist = []string{"read_file", "present_files"}
	if !slices.Equal(resolve(base).Extra, []string{"present_files"}) || len(resolve(rev).Extra) != 0 {
		t.Fatal("explicit worker-only presentation scope")
	}
	engine.policy.Allowlist = []string{"mcp_docs_lookup"}
	if len(resolve(base).MCPServers) != 1 {
		t.Fatal("named resource missing")
	}
	engine.policy.Denylist = []string{"mcp_docs_lookup"}
	if len(resolve(base).MCPServers) != 0 {
		t.Fatal("denied service restored")
	}
	for _, bad := range []TeamSelection{{Kind: "coordinate"}, {Kind: "work", Permission: "ask"}, {Kind: "work", Role: "architect", Extra: []string{"bash"}}, {Kind: "work", Role: "architect", Directories: []string{"."}}} {
		if s.inheritRole(&bad) == nil {
			t.Fatal("accepted invalid automatic selection", bad)
		}
	}
}
