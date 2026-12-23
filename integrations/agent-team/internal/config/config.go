// Package config reads agent-team.toml: the team database and the member
// profiles, each of which is one local DeerFlow daemon reached through the
// Rust Bridge in ACP v2 mode.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
	"github.com/pelletier/go-toml/v2"
)

const (
	PermissionAsk  = "ask"
	PermissionAuto = "auto"
	PermissionFull = "full_access"
	PermissionDeny = "deny"
)

type Config struct {
	// Database is the team SQLite file. Relative paths resolve against the
	// configuration directory.
	Database string `toml:"database"`
	// MaxActive bounds member runs admitted at once across all teams.
	MaxActive int `toml:"max_active"`
	// MCPCommand is the absolute path of this program, started by member
	// daemons as the team tool server. Defaults to the running executable.
	MCPCommand string `toml:"mcp_command"`
	// MCPListen is the host:port where `agent-team serve` hosts the
	// Streamable HTTP team tool MCP server (required for remote profiles).
	MCPListen string `toml:"mcp_listen"`
	// MCPURL is the externally reachable base URL for the coordinator's HTTP
	// MCP endpoint (for example https://coord.example/mcp). When empty and
	// mcp_listen binds a non-wildcard port, defaults to http://<mcp_listen>/mcp.
	MCPURL string `toml:"mcp_url"`
	// DrainTimeoutSeconds bounds how long serve waits for started member
	// runs after the first stop signal; 0 selects 600.
	DrainTimeoutSeconds int `toml:"drain_timeout_seconds"`
	// HistoryRetentionDays removes handoff chains whose jobs all finished
	// that many days ago; unset selects 90 and 0 keeps them.
	HistoryRetentionDays *int `toml:"history_retention_days"`
	// HandoffTimeoutMinutes is how long a member waits for a peer request's
	// answer before it receives a timeout receipt and the request is
	// cancelled; unset selects 120 and 0 waits indefinitely. A send_member
	// call may set its own timeout.
	HandoffTimeoutMinutes *int `toml:"handoff_timeout_minutes"`
	// Log is the service log file; empty logs to stderr.
	Log      string             `toml:"log"`
	Profiles map[string]Profile `toml:"profiles"`

	Path string `toml:"-"`
}

// Profile describes one member daemon. Its config gives the member its
// model, persona (local_acp.prompt_overlay), skills and memory.
type Profile struct {
	Description string `toml:"description"`
	// DesktopRoot uses an installed DeerFlow desktop: its Bridge, daemon,
	// configuration and data, so member conversations show in the desktop.
	// Fields set explicitly still win.
	DesktopRoot string `toml:"desktop_root"`
	// MaxActive bounds this profile's member runs, matching the daemon's
	// local_acp.max_active_runs; 0 applies only the global max_active.
	MaxActive int `toml:"max_active"`
	// Bridge is the absolute path of the Rust `deerflow-acp` Bridge.
	Bridge string `toml:"bridge"`
	// RemoteURL connects this profile to a remote `deerflow-acp --gateway`
	// endpoint via `deerflow-acp --protocol v2 --remote <url>`.
	RemoteURL string `toml:"remote_url"`
	// TokenEnv names the environment variable holding the remote gateway Bearer token.
	TokenEnv string `toml:"token_env"`
	// MCPURL optionally overrides the coordinator's mcp_url for this profile
	// (useful when different hosts reach the coordinator over different addresses).
	// ExternalMCP exposes administrator-configured Streamable HTTP catalogs.
	// They still require daemon transport approval and per-tool grants.
	ExternalMCP map[string]string `toml:"external_mcp"`
	MCPURL      string            `toml:"mcp_url"`
	Config      string            `toml:"config"`
	RuntimeDir  string            `toml:"runtime_dir"`
	DataDir     string            `toml:"data_dir"`
	Daemon      string            `toml:"daemon"`
	Args        []string          `toml:"args"`
	Env         []string          `toml:"env"`
	// Workspace is the session working directory; members of a team that
	// share files should share a workspace.
	Workspace string `toml:"workspace"`
	// Permission selects per-call review, automatic tool approval, or denial.
	Permission          string `toml:"permission"`
	StartTimeoutSeconds int    `toml:"start_timeout_seconds"`
	// BridgeLog receives the Bridge's stderr; empty discards it.
	BridgeLog string `toml:"bridge_log"`

	Name string `toml:"-"`
}

var profileName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

// GrantKey binds a planned edit to the original physical workspace.
func (c *Config) GrantKey(profile, target string) (string, error) {
	p, ok := c.Profiles[profile]
	if !ok {
		return "", team.Invalid("member profile is unavailable")
	}
	if target == "" {
		return "", nil
	}
	if p.IsRemote() || p.Permission == PermissionDeny {
		return "", team.Invalid("only local profiles with write permission can edit files")
	}
	return team.ArtifactKey(p.Workspace, target)
}

// Load reads and validates a configuration file.
func Load(path string) (*Config, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return nil, err
	}
	var c Config
	dec := toml.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err = dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("%s: %w", abs, err)
	}
	c.Path = abs
	if err = c.normalize(); err != nil {
		return nil, fmt.Errorf("%s: %w", abs, err)
	}
	return &c, nil
}

func (c *Config) resolve(p string) string {
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(filepath.Dir(c.Path), p)
}

func (c *Config) normalize() error {
	if c.Database == "" {
		c.Database = "data/agent-team.sqlite3"
	}
	c.Database = c.resolve(c.Database)
	c.Log = c.resolve(c.Log)
	if c.MaxActive == 0 {
		c.MaxActive = 4
	}
	if c.MaxActive < 1 || c.MaxActive > 64 {
		return errors.New("max_active must be between 1 and 64")
	}
	if c.DrainTimeoutSeconds == 0 {
		c.DrainTimeoutSeconds = 600
	}
	if c.DrainTimeoutSeconds < 1 {
		return errors.New("drain_timeout_seconds must be positive")
	}
	if c.HistoryRetentionDays == nil {
		days := 90
		c.HistoryRetentionDays = &days
	}
	if *c.HistoryRetentionDays < 0 {
		return errors.New("history_retention_days must not be negative")
	}
	if c.HandoffTimeoutMinutes == nil {
		minutes := 120
		c.HandoffTimeoutMinutes = &minutes
	}
	if *c.HandoffTimeoutMinutes < 0 || *c.HandoffTimeoutMinutes > 24*60 {
		return errors.New("handoff_timeout_minutes must be 0 to 1440")
	}
	c.MCPListen = strings.TrimSpace(c.MCPListen)
	c.MCPURL = strings.TrimSpace(c.MCPURL)
	if c.MCPListen != "" {
		host, port, err := net.SplitHostPort(c.MCPListen)
		if err != nil || port == "" {
			return fmt.Errorf("mcp_listen %q must be host:port", c.MCPListen)
		}
		if c.MCPURL == "" {
			if host == "" || host == "0.0.0.0" || host == "::" {
				return errors.New("mcp_url is required when mcp_listen binds a wildcard address")
			}
			if port != "0" {
				c.MCPURL = "http://" + net.JoinHostPort(host, port) + "/mcp"
			}
		}
	} else if c.MCPURL != "" {
		return errors.New("mcp_listen is required when mcp_url is set")
	}
	if c.MCPURL != "" {
		normalized, err := normalizeMCPURL(c.MCPURL)
		if err != nil {
			return fmt.Errorf("mcp_url: %w", err)
		}
		c.MCPURL = normalized
	}
	if c.MCPCommand == "" {
		exe, err := os.Executable()
		if err != nil {
			return fmt.Errorf("cannot locate this executable for mcp_command: %w", err)
		}
		c.MCPCommand = exe
	}
	if real, err := filepath.EvalSymlinks(c.MCPCommand); err == nil {
		c.MCPCommand = real
	}
	if !filepath.IsAbs(c.MCPCommand) {
		return errors.New("mcp_command must be an absolute path")
	}
	// An empty roster of profiles is valid for setup and browsing history.
	// The scheduler and dispatch paths require an available execution profile.
	for name, p := range c.Profiles {
		if !profileName.MatchString(name) {
			return fmt.Errorf("profile name %q must use letters, digits, '.', '_' or '-'", name)
		}
		p.Name = name
		seenServices := make(map[string]bool, len(p.ExternalMCP))
		for server, endpoint := range p.ExternalMCP {
			key := strings.ToLower(server)
			if !profileName.MatchString(server) || key == "agent-team" || seenServices[key] {
				return fmt.Errorf("profile %q invalid or reserved external MCP server %q", name, server)
			}
			seenServices[key] = true
			normalized, err := normalizeMCPURL(endpoint)
			if err != nil || normalized != endpoint {
				return fmt.Errorf("profile %q external MCP server %q needs a canonical HTTP(S) endpoint without credentials or query", name, server)
			}
		}
		for _, f := range []*string{&p.DesktopRoot, &p.Bridge, &p.Config, &p.RuntimeDir, &p.DataDir, &p.Daemon, &p.Workspace, &p.BridgeLog} {
			*f = c.resolve(*f)
		}
		if root := p.DesktopRoot; root != "" {
			if _, err := os.Stat(filepath.Join(root, executable("deerflow-acpd"))); err != nil {
				return fmt.Errorf("profile %q desktop_root must contain the deerflow-acpd executable", name)
			}
			for _, d := range []struct {
				field *string
				path  string
			}{
				{&p.Bridge, executable("deerflow-acp")},
				{&p.Daemon, executable("deerflow-acpd")},
				{&p.Config, "user-data/config/config.yaml"},
				{&p.RuntimeDir, "user-data/runtime/acp-go"},
			} {
				if *d.field == "" {
					*d.field = filepath.Join(root, d.path)
				}
			}
		}
		if p.MaxActive < 0 || p.MaxActive > 64 {
			return fmt.Errorf("profile %q max_active must be between 0 and 64", name)
		}
		p.RemoteURL = strings.TrimSpace(p.RemoteURL)
		p.TokenEnv = strings.TrimSpace(p.TokenEnv)
		p.MCPURL = strings.TrimSpace(p.MCPURL)
		if p.MCPURL != "" {
			if c.MCPListen == "" {
				return fmt.Errorf("profile %q mcp_url requires global mcp_listen", name)
			}
			normalized, err := normalizeMCPURL(p.MCPURL)
			if err != nil {
				return fmt.Errorf("profile %q mcp_url: %w", name, err)
			}
			p.MCPURL = normalized
		}
		if p.TokenEnv != "" && strings.ContainsAny(p.TokenEnv, "= \t\r\n\x00") {
			return fmt.Errorf("profile %q token_env must be a valid environment variable name", name)
		}
		if p.RemoteURL != "" {
			if err := validateRemoteURL(p.RemoteURL); err != nil {
				return fmt.Errorf("profile %q remote_url: %w", name, err)
			}
			if p.DesktopRoot != "" || p.Config != "" || p.Daemon != "" || p.RuntimeDir != "" || p.DataDir != "" {
				return fmt.Errorf("profile %q is remote and cannot set desktop_root, config, daemon, runtime_dir or data_dir", name)
			}
			if p.Bridge == "" {
				return fmt.Errorf("profile %q needs bridge", name)
			}
			if c.MCPListen == "" {
				return fmt.Errorf("profile %q is remote and requires mcp_listen", name)
			}
		} else {
			if p.Bridge == "" || p.RuntimeDir == "" || p.Workspace == "" {
				return fmt.Errorf("profile %q needs bridge, runtime_dir and workspace", name)
			}
			if p.TokenEnv != "" && !slices.Contains(p.Args, "--remote") {
				return fmt.Errorf("profile %q token_env is only valid for remote profiles", name)
			}
		}
		switch p.Permission {
		case "":
			p.Permission = PermissionAsk
		case PermissionAsk, PermissionAuto, PermissionFull, PermissionDeny:
		default:
			return fmt.Errorf("profile %q has an invalid approval ceiling", name)
		}
		if p.StartTimeoutSeconds == 0 {
			p.StartTimeoutSeconds = 120
		}
		if p.StartTimeoutSeconds < 1 {
			return fmt.Errorf("profile %q start_timeout_seconds must be positive", name)
		}
		c.Profiles[name] = p
	}
	return nil
}

func executable(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

// Retention is how long finished chains are kept; 0 keeps them.
func (c *Config) Retention() time.Duration {
	if c.HistoryRetentionDays == nil {
		return 0
	}
	return time.Duration(*c.HistoryRetentionDays) * 24 * time.Hour
}

// HandoffTimeout is the default wait for a peer request; 0 waits indefinitely.
func (c *Config) HandoffTimeout() time.Duration {
	if c.HandoffTimeoutMinutes == nil {
		return 0
	}
	return time.Duration(*c.HandoffTimeoutMinutes) * time.Minute
}

func (c *Config) DrainTimeout() time.Duration {
	return time.Duration(c.DrainTimeoutSeconds) * time.Second
}

func (p Profile) StartTimeout() time.Duration {
	return time.Duration(p.StartTimeoutSeconds) * time.Second
}

// IsRemote reports whether this profile connects to a remote ACP gateway.
func (p Profile) IsRemote() bool {
	return p.RemoteURL != "" || slices.Contains(p.Args, "--remote")
}

// ToolKey pins an automatic grant to the member's original connection.
// Permission is intentionally reloaded separately before each tool call.
func (p Profile) ToolKey(sessionID string) string {
	parts := []string{p.Name, p.RemoteURL, p.Bridge, p.TokenEnv, p.Workspace,
		p.DesktopRoot, p.Config, p.Daemon, p.RuntimeDir, p.DataDir, p.MCPURL,
		strings.Join(p.Args, "\x00"), strings.Join(p.Env, "\x00"), sessionID}
	for _, name := range p.ExternalMCPNames() {
		parts = append(parts, name, p.ExternalMCP[name])
	}
	return team.Identity(parts...)
}

func (p Profile) ExternalMCPNames() []string {
	names := make([]string, 0, len(p.ExternalMCP))
	for name := range p.ExternalMCP {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// EffectiveMCPURL returns the HTTP MCP base URL used for this profile.
func (p Profile) EffectiveMCPURL(cfg *Config) string {
	if p.MCPURL != "" {
		return p.MCPURL
	}
	if cfg != nil {
		return cfg.MCPURL
	}
	return ""
}

// UsesHTTPMCP reports whether sessions for this profile receive team tools
// over Streamable HTTP MCP rather than local stdio MCP.
func (p Profile) UsesHTTPMCP(cfg *Config) bool {
	return p.IsRemote() || p.MCPURL != "" || (cfg != nil && cfg.MCPListen != "" && p.DesktopRoot == "")
}

func validateRemoteURL(raw string) error {
	if strings.ContainsAny(raw, " \t\r\n\x00#") {
		return errors.New("must be an absolute HTTP(S) URL without fragment")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil {
		return errors.New("must be an absolute HTTP(S) URL without credentials")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return errors.New("must use http or https")
	}
	return nil
}

func normalizeMCPURL(raw string) (string, error) {
	if strings.ContainsAny(raw, " \t\r\n\x00#?\\") {
		return "", errors.New("must be an absolute HTTP(S) URL without query, fragment or backslash")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("must be an absolute HTTP(S) URL without credentials, query or fragment")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", errors.New("must use http or https")
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = "/mcp"
		u.RawPath = ""
	} else {
		u.Path = strings.TrimRight(u.Path, "/")
		u.RawPath = ""
	}
	return u.String(), nil
}

// BridgeArgs starts the Bridge in ACP v2 mode. Remote profiles connect via
// `--remote URL`; local profiles pass either `--mcp-allow-url-prefix` (when
// using HTTP MCP) or `--mcp-allow-command` (when using stdio MCP).
func (p Profile) BridgeArgs(mcpCommand, mcpURLPrefix string) []string {
	if p.RemoteURL != "" {
		args := []string{"--protocol", "v2", "--remote", p.RemoteURL}
		if p.TokenEnv != "" {
			args = append(args, "--token-env", p.TokenEnv)
		}
		return append(args, p.Args...)
	}
	args := []string{"--protocol", "v2", "--runtime-dir", p.RuntimeDir}
	if p.Config != "" {
		args = append(args, "--config", p.Config)
	}
	if p.DataDir != "" {
		args = append(args, "--data-dir", p.DataDir)
	}
	if p.Daemon != "" {
		args = append(args, "--daemon", p.Daemon)
	}
	if mcpURLPrefix != "" {
		args = append(args, "--mcp-allow-url-prefix", mcpURLPrefix)
	} else if mcpCommand != "" {
		args = append(args, "--mcp-allow-command", mcpCommand)
	}
	return append(args, p.Args...)
}

// ProfileNames lists profiles in a stable order.
func (c *Config) ProfileNames() []string {
	names := make([]string, 0, len(c.Profiles))
	for name := range c.Profiles {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
