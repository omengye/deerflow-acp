package acp

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The role named default is a normal selection. Only @none clears a role.
// Exercise the same v2 config messages against a locked coordinator session.
func TestNativeTeamSessionOptions(t *testing.T) {
	bridge, daemon := os.Getenv("DEERFLOW_TEST_BRIDGE"), os.Getenv("DEERFLOW_TEST_GO_DAEMON")
	if testing.Short() || bridge == "" || daemon == "" {
		t.Skip("requires native Bridge and daemon")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
	defer cancel()
	dir := t.TempDir()
	ws, rt, data, path := filepath.Join(dir, "project"), filepath.Join(dir, "runtime"), filepath.Join(dir, "data"), filepath.Join(dir, "config.yaml")
	for _, d := range []string{ws, rt, data} {
		if err := os.Mkdir(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	cfg := `config_version: eino-harness-v1
local_acp:
  permission_mode: dangerous
  session_cleanup_enabled: false
models:
  - name: fixture
    provider: openai
    model: fixture
    api_key: fixture-only
    base_url: http://127.0.0.1:1/v1
    context_window: 131072
default_model: fixture
subagents:
  enabled: true
  custom_agents:
    default:
      description: Inspect reports
      usage: shared
      system_prompt: Check the referenced report
      tools: [read_file]
      skills: []
skills:
  enabled: false
summarization:
  enabled: false
memory:
  enabled: false
`
	if err := os.WriteFile(path, []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = exec.Command(bridge, "--stop-daemon", "--config", path, "--runtime-dir", rt).Run() }()
	c, err := Start(ctx, Spec{Command: bridge, Dir: dir, Args: []string{"--protocol", "v2", "--daemon", daemon, "--runtime-dir", rt, "--config", path, "--data-dir", data}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	set := func(id, key, value string) (sessionOptions, error) {
		var out sessionOptions
		err := c.peer.call(ctx, "session/set_config_option", map[string]string{"sessionId": id, "configId": key, "type": "id", "value": value}, &out)
		return out, err
	}
	plain, err := c.NewSession(ctx, ws, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"default", "@none"} {
		options, err := set(plain, "role", name)
		if err != nil {
			t.Fatalf("role %q: %v", name, err)
		}
		var actual string
		for _, option := range options.Options {
			if option.ID == "role" {
				if err := json.Unmarshal(option.Value, &actual); err != nil {
					t.Fatal(err)
				}
			}
		}
		if actual != name {
			t.Fatalf("role: got %q want %q", actual, name)
		}
	}
	s := Selection{ExecutionKind: "coordinate", Role: "default", Seat: "lead", Permission: "deny"}
	plans, err := c.ResolveTeam(ctx, ws, []Selection{s})
	if err != nil {
		t.Fatal(err)
	}
	m := Marker{Scope: rand.Text(), Request: rand.Text(), Proof: rand.Text() + rand.Text(), Kind: s.ExecutionKind}
	id, ver, err := c.NewManaged(ctx, ws, nil, m)
	if err != nil {
		t.Fatal(err)
	}
	binding, err := c.BindTeam(ctx, id, ver, m, s, plans[0], "", "")
	if err != nil {
		t.Fatal(err)
	}
	denied := func(key string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(strings.ToLower(err.Error()), "permission denied") {
			t.Fatalf("%s mutation: %v", key, err)
		}
	}
	for _, kv := range [][2]string{{"role", "@none"}, {"model", "fixture"}, {"approval", "allow_always"}, {"subagent", "on"}, {"reasoning_effort", "high"}, {"mode", "plan"}} {
		_, err := set(id, kv[0], kv[1])
		denied(kv[0], err)
	}
	if err := c.VerifyManaged(ctx, m, binding); err != nil {
		t.Fatal(err)
	}
}
