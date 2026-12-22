package service_test

import (
	"context"
	"crypto/rand"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/acp"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/config"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/service"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNativeTeamManagedBinding(t *testing.T) {
	for _, transport := range []string{"stdio", "gateway"} {
		t.Run(transport, func(t *testing.T) {
			bridge, daemon := os.Getenv("DEERFLOW_TEST_BRIDGE"), os.Getenv("DEERFLOW_TEST_GO_DAEMON")
			if bridge == "" || daemon == "" || testing.Short() {
				t.Skip("set DEERFLOW_TEST_BRIDGE and DEERFLOW_TEST_GO_DAEMON")
			}
			final := "OK"
			model := nativeModel(t, final)
			t.Cleanup(model.Close)

			dir := t.TempDir()
			ws, runtimeDir, dataDir := filepath.Join(dir, "ws"), filepath.Join(dir, "runtime"), filepath.Join(dir, "data")
			for _, d := range []string{ws, runtimeDir, dataDir} {
				if err := os.MkdirAll(d, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			daemonConfig := filepath.Join(dir, "config.yaml")
			yaml := "config_version: eino-harness-v1\nlocal_acp:\n  permission_mode: dangerous\n  session_cleanup_enabled: false\n" +
				"models:\n  - name: fixture\n    provider: openai\n    model: fixture\n    api_key: fixture-only-key\n    base_url: " + model.URL + "/v1\n    context_window: 131072\n" +
				"default_model: fixture\nsubagents:\n  enabled: false\n  custom_agents:\n    verifier:\n      description: Check files\n      usage: team_only\n      system_prompt: Verify files\n      tools: [read_file]\n      skills: []\nskills:\n  enabled: false\nsummarization:\n  enabled: false\nmemory:\n  enabled: false\n"
			if err := os.WriteFile(daemonConfig, []byte(yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			self, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			if packaged := os.Getenv("DEERFLOW_TEST_TEAM_MCP"); packaged != "" {
				self = packaged
			}
			if self, err = filepath.EvalSymlinks(self); err != nil {
				t.Fatal(err)
			}
			cfg := &config.Config{Database: filepath.Join(dir, "team#native.sqlite3"), MaxActive: 4, MCPCommand: self, Profiles: map[string]config.Profile{
				"member": {Name: "member", Bridge: bridge, Daemon: daemon, Config: daemonConfig, RuntimeDir: runtimeDir, DataDir: dataDir, Workspace: ws, Permission: config.PermissionAsk, StartTimeoutSeconds: 90},
			}}
			t.Cleanup(func() {
				stop := exec.Command(bridge, "--stop-daemon", "--config", daemonConfig, "--runtime-dir", runtimeDir)
				_ = stop.Run()
			})

			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			defer cancel()
			p := cfg.Profiles["member"]
			dial := service.BridgeDialer(cfg)
			cwd := ws
			if transport == "gateway" {
				dial, _ = nativeGateway(t, cfg)
				cwd = "/not-the-host-workspace"
			}
			c, err := dial(ctx, p)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			info, err := c.TeamCapabilities(ctx, cwd)
			if err != nil {
				t.Fatal(err)
			}
			missing := map[string]any{"nodeId": info["nodeId"], "workspaceKey": info["workspaceKey"], "supportedScopes": []any{"readWorkspace"}}
			write := acp.Selection{ExecutionKind: "work", Seat: "worker", Permission: "ask"}
			write.WriteFiles = []string{"report.md"}
			if _, e := c.ResolveAtNode(ctx, cwd, missing, []acp.Selection{write}); e == nil || !strings.Contains(e.Error(), "unsupported_scope: writeFiles") {
				t.Fatalf("missing target check: %v", e)
			}
			s := acp.Selection{ExecutionKind: "coordinate", Role: "verifier", Seat: "reviewer", Permission: "deny"}
			plans, err := c.ResolveTeam(ctx, cwd, []acp.Selection{s})
			if err != nil {
				t.Fatal(err)
			}
			if plans[0].Effective.RoleRevision == "" || info["workspaceKey"] != plans[0].Effective.WorkspaceKey {
				t.Fatal("role or workspace drift")
			}
			m := acp.Marker{Scope: rand.Text(), Request: rand.Text(), Proof: rand.Text() + rand.Text(), Kind: s.ExecutionKind}
			id, ver, err := c.NewManaged(ctx, cwd, nil, m)
			if err != nil {
				t.Fatal(err)
			}
			pending, err := c.TeamBinding(ctx, "", m)
			if err != nil || pending.SessionID != id || pending.Valid {
				t.Fatalf("pending lookup: %v %+v", err, pending)
			}
			wrong := m
			wrong.Proof = rand.Text() + rand.Text()
			if _, err := c.TeamBinding(ctx, id, wrong); err == nil {
				t.Fatal("scope probe accepted wrong owner")
			}
			b, err := c.BindTeam(ctx, id, ver, m, s, plans[0], "", "")
			if err != nil {
				t.Fatal(err)
			}
			again, err := c.BindTeam(ctx, id, ver, m, s, plans[0], "", "")
			if err != nil || again.ID != b.ID {
				t.Fatalf("duplicate bind %v", err)
			}
			if err = c.DiscardUnusedTeam(ctx, id, wrong); err == nil {
				t.Fatal("discard accepted wrong owner")
			}
			if err = c.SetTeamApproval(ctx, id); err == nil {
				t.Fatal("managed session mutable")
			}
			if err = c.CloseSession(ctx, id); err != nil {
				t.Fatal(err)
			}
			if err = c.ResumeManaged(ctx, cwd, nil, m, b); err != nil {
				t.Fatal(err)
			}
			msg, err := c.Prompt(ctx, id, "Verify this binding", "discard-control")
			if err != nil {
				t.Fatal(err)
			}
			for {
				state, err := c.Execution(ctx, id, acp.RunID(msg))
				if err != nil || state.Status == "failed" || state.Status == "cancelled" {
					t.Fatalf("control: %s %v", state.Status, err)
				}
				if state.Status == "completed" {
					break
				}
				select {
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				case <-time.After(50 * time.Millisecond):
				}
			}
			if err = c.DiscardUnusedTeam(ctx, id, m); err == nil {
				t.Fatal("discarded admitted prompt")
			}
			if err = c.VerifyManaged(ctx, m, b); err != nil {
				t.Fatal(err)
			}
		})
	}
}
