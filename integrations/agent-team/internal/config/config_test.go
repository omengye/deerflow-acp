package config_test

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/config"
)

func writeTOML(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agent-team.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestExternalMCPIdentity(t *testing.T) {
	load := func(name, url string) (*config.Config, error) {
		return config.Load(writeTOML(t, `[profiles.local]
bridge="bridge"
runtime_dir="runtime"
workspace="workspace"
external_mcp={"`+name+`"="`+url+`"}
`))
	}
	for _, name := range []string{"agent-team", "Agent-Team", "a/b", ""} {
		if _, err := load(name, "https://reports.example/mcp"); err == nil {
			t.Fatalf("accepted reserved name %q", name)
		}
	}
	for _, url := range []string{"https://user@reports.example/mcp", "https://reports.example/mcp?key=private", "file:///demo"} {
		if _, err := load("external", url); err == nil {
			t.Fatal("accepted unsafe endpoint")
		}
	}
	cfg, err := load("external", "https://reports.example/mcp")
	if err != nil {
		t.Fatal(err)
	}
	p := cfg.Profiles["local"]
	before := p.ToolKey("id")
	p.ExternalMCP["external"] = "https://reports.example/other"
	if before == p.ToolKey("id") || strings.Contains(strings.Join(p.BridgeArgs("coordinator", ""), " "), "reports.example") {
		t.Fatal("resource not pinned or transport implicitly allowed")
	}
}

func TestAlwaysPermissionAndRemoteGrant(t *testing.T) {
	path := writeTOML(t, `
mcp_listen = "127.0.0.1:9090"
[profiles.remote]
bridge = "/opt/deerflow/deerflow-acp"
remote_url = "https://host-b.example:8787/acp"
token_env = "HOST_B_TOKEN"
permission = "allow_always"
`)
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Profiles["remote"].Permission != config.PermissionAlways {
		t.Fatal("permission not loaded")
	}
	if _, err = cfg.GrantKey("remote", "report.md"); err == nil {
		t.Fatal("remote write grant")
	}
}

func TestRemoteProfileAndHTTPMCPConfig(t *testing.T) {
	path := writeTOML(t, `
mcp_listen = "127.0.0.1:9090"

[profiles.remote_a]
description = "Remote reviewer"
bridge = "/opt/deerflow/deerflow-acp"
remote_url = "https://host-b.example:8787/acp"
token_env = "HOST_B_TOKEN"
permission = "deny"

[profiles.local_b]
bridge = "/opt/deerflow/deerflow-acp"
runtime_dir = "/srv/b/runtime"
workspace = "/srv/b/workspace"
`)
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if cfg.MCPURL != "http://127.0.0.1:9090/mcp" {
		t.Fatalf("MCPURL = %q, want http://127.0.0.1:9090/mcp", cfg.MCPURL)
	}
	ra := cfg.Profiles["remote_a"]
	if !ra.IsRemote() || !ra.UsesHTTPMCP(cfg) {
		t.Fatalf("remote_a flags: remote=%v http=%v", ra.IsRemote(), ra.UsesHTTPMCP(cfg))
	}
	if got := ra.BridgeArgs(cfg.MCPCommand, ra.EffectiveMCPURL(cfg)); !reflect.DeepEqual(got, []string{
		"--protocol", "v2", "--remote", "https://host-b.example:8787/acp", "--token-env", "HOST_B_TOKEN",
	}) {
		t.Fatalf("remote BridgeArgs = %v", got)
	}
	lb := cfg.Profiles["local_b"]
	if lb.IsRemote() || !lb.UsesHTTPMCP(cfg) {
		t.Fatalf("local_b flags: remote=%v http=%v", lb.IsRemote(), lb.UsesHTTPMCP(cfg))
	}
	if got := lb.BridgeArgs(cfg.MCPCommand, lb.EffectiveMCPURL(cfg)); !strings.Contains(strings.Join(got, " "), "--mcp-allow-url-prefix http://127.0.0.1:9090/mcp") {
		t.Fatalf("local HTTP BridgeArgs = %v", got)
	}
	if got := lb.BridgeArgs("/opt/agent-team", ""); !strings.Contains(strings.Join(got, " "), "--mcp-allow-command /opt/agent-team") {
		t.Fatalf("local stdio BridgeArgs = %v", got)
	}
}

func TestConfigRejectsInvalidRemoteAndWildcardSettings(t *testing.T) {
	cases := []struct {
		name string
		toml string
		want string
	}{
		{
			name: "remote without mcp_listen",
			toml: `
[profiles.r]
bridge = "/opt/bridge"
remote_url = "http://host-b:8787/acp"
`,
			want: "requires mcp_listen",
		},
		{
			name: "remote with runtime_dir",
			toml: `
mcp_listen = "127.0.0.1:9090"
[profiles.r]
bridge = "/opt/bridge"
remote_url = "http://host-b:8787/acp"
runtime_dir = "/tmp/rt"
`,
			want: "cannot set desktop_root, config, daemon, runtime_dir or data_dir",
		},
		{
			name: "wildcard mcp_listen without mcp_url",
			toml: `
mcp_listen = "0.0.0.0:9090"
[profiles.r]
bridge = "/opt/bridge"
remote_url = "http://host-b:8787/acp"
`,
			want: "mcp_url is required",
		},
		{
			name: "mcp_url without mcp_listen",
			toml: `
mcp_url = "https://coord.example/mcp"
[profiles.l]
bridge = "/opt/bridge"
runtime_dir = "/tmp/rt"
workspace = "/tmp/ws"
`,
			want: "mcp_listen is required",
		},
		{
			name: "invalid remote_url scheme",
			toml: `
mcp_listen = "127.0.0.1:9090"
[profiles.r]
bridge = "/opt/bridge"
remote_url = "ftp://host-b/acp"
`,
			want: "must use http or https",
		},
		{
			name: "invalid token_env",
			toml: `
mcp_listen = "127.0.0.1:9090"
[profiles.r]
bridge = "/opt/bridge"
remote_url = "http://host-b:8787/acp"
token_env = "BAD=NAME"
`,
			want: "token_env",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeTOML(t, tc.toml)
			_, err := config.Load(path)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got err=%v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestProfileMCPURLOverridesGlobal(t *testing.T) {
	path := writeTOML(t, `
mcp_listen = "0.0.0.0:9090"
mcp_url = "https://coord.internal/mcp/"

[profiles.r]
bridge = "/opt/bridge"
remote_url = "https://host-b/acp"
mcp_url = "http://100.64.0.1:9090"
`)
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MCPURL != "https://coord.internal/mcp" {
		t.Fatalf("global MCPURL = %q", cfg.MCPURL)
	}
	if got := cfg.Profiles["r"].EffectiveMCPURL(cfg); got != "http://100.64.0.1:9090/mcp" {
		t.Fatalf("profile EffectiveMCPURL = %q", got)
	}
}
