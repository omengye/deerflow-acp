package service_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/acp"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/service"
)

// Keep a real client attached while racing two management calls. Inspecting
// the same connection avoids an accidental daemon restart on the read path.
func TestNativeTeamPublicationBoundary(t *testing.T) {
	cfg, _ := nativeFixture(t, "ok", `  custom_agents:
    architect:
      description: Inspect
      system_prompt: First role
      usage: team_only
      tools: [read_file]
      skills: []
`)
	p := cfg.Profiles["member"]
	ctx, cancel := context.WithTimeout(t.Context(), 75*time.Second)
	defer cancel()
	base, err := os.ReadFile(p.Config)
	if err != nil {
		t.Fatal(err)
	}
	dial := service.BridgeDialer(cfg)
	c, err := dial(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	inspect := func(c *acp.Client) [2]string {
		t.Helper()
		res, err := c.ResolveTeam(ctx, p.Workspace, []acp.Selection{{Role: "architect", ExecutionKind: "work", Seat: "worker", Permission: "deny"}})
		if err != nil || len(res) != 1 {
			t.Fatalf("resolve: %v", err)
		}
		e := res[0].Effective
		return [2]string{e.RoleRevision, e.RouteRevision}
	}
	initial := inspect(c)
	manage := func(operation string, previous, current []byte) string {
		body := `{"operation":"models.reload"}`
		if operation == "roles.reload" {
			body = fmt.Sprintf(`{"operation":"roles.reload","expectedAppliedRevision":"%x","savedRevision":"%x"}`, sha256.Sum256(previous), sha256.Sum256(current))
		}
		cmd := exec.CommandContext(ctx, p.Bridge, "--manage", "--config", p.Config, "--runtime-dir", p.RuntimeDir)
		cmd.Stdin = strings.NewReader(body)
		raw, err := cmd.CombinedOutput()
		if len(raw) == 0 {
			return fmt.Sprint(err)
		}
		return string(raw)
	}
	write := func(data []byte) {
		t.Helper()
		if err := os.WriteFile(p.Config, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, bad := range []string{"      usage: invalid", "      usage: team_only\n      model: unavailable"} {
		data := []byte(strings.Replace(string(base), "      usage: team_only", bad, 1))
		write(data)
		reply := manage("roles.reload", base, data)
		if strings.Contains(reply, `"ok":true`) || !strings.Contains(reply, `"error"`) || inspect(c) != initial {
			t.Fatalf("bad role accepted: %.280s", reply)
		}
	}
	role := []byte(strings.Replace(string(base), "First role", "Second role", 1))
	write(role)
	if reply := manage("roles.reload", []byte("wrong"), role); !strings.Contains(reply, "revision_conflict") || inspect(c) != initial {
		t.Fatalf("stale: %.280s", reply)
	}
	// Only the role domain changed. A concurrent models.reload may reject
	// the edit or report a no-op after role publication.
	race := func(before, after []byte, expected [2]string, mixed bool) [2]string {
		t.Helper()
		gate := make(chan struct{})
		roles, models := make(chan string, 1), make(chan string, 1)
		go func() { <-gate; roles <- manage("roles.reload", before, after) }()
		go func() { <-gate; models <- manage("models.reload", before, after) }()
		close(gate)
		var seen [][2]string
		for range 4 {
			seen = append(seen, inspect(c))
		}
		r, m := <-roles, <-models
		current := inspect(c)
		for _, v := range seen {
			if v != current && v != expected {
				t.Fatal("partial snapshot", v)
			}
		}
		if mixed {
			if current != expected || !strings.Contains(r, "restart_required") || !strings.Contains(m, "restart_required") {
				t.Fatalf("partial update: %.200s %.200s", r, m)
			}
		} else if current[0] == expected[0] || current[1] != expected[1] || !strings.Contains(r, `"ok":true`) || !(strings.Contains(m, "restart_required") || strings.Contains(m, `"ok":true`)) {
			t.Fatalf("role publication: %.200s %.200s", r, m)
		}
		return current
	}
	applied := race(base, role, initial, false)
	mixed := []byte(strings.Replace(strings.Replace(string(role), "Second role", "Third role", 1), "    model: fixture", "    model: replacement", 1))
	write(mixed)
	race(role, mixed, applied, true)
	c.Close()
	if out, err := exec.CommandContext(ctx, p.Bridge, "--stop-daemon", "--config", p.Config, "--runtime-dir", p.RuntimeDir).CombinedOutput(); err != nil {
		t.Fatalf("stop isolated daemon: %v %.160s", err, out)
	}
	reopened, err := dial(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	final := inspect(reopened)
	if final[0] == applied[0] || final[1] == applied[1] || inspect(reopened) != final {
		t.Fatal("missing role/route readback after single restart", applied, final)
	}
	t.Log("invalid roles and stale revisions rejected, no partial change, both revisions read back after one restart")
}
