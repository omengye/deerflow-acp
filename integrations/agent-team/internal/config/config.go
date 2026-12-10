// Package config reads agent-team.toml: the team database and the member
// profiles, each of which is one local DeerFlow daemon reached through the
// Rust Bridge in ACP v2 mode.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"time"

	"github.com/pelletier/go-toml/v2"
)

const (
	PermissionAsk  = "ask"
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
	Bridge     string   `toml:"bridge"`
	Config     string   `toml:"config"`
	RuntimeDir string   `toml:"runtime_dir"`
	DataDir    string   `toml:"data_dir"`
	Daemon     string   `toml:"daemon"`
	Args       []string `toml:"args"`
	Env        []string `toml:"env"`
	// Workspace is the session working directory; members of a team that
	// share files should share a workspace.
	Workspace string `toml:"workspace"`
	// Permission decides writes to a task's granted artifact: ask (default)
	// waits for `agent-team task approve`, deny rejects every tool request.
	// Other tool requests are always rejected.
	Permission          string `toml:"permission"`
	StartTimeoutSeconds int    `toml:"start_timeout_seconds"`
	// BridgeLog receives the Bridge's stderr; empty discards it.
	BridgeLog string `toml:"bridge_log"`

	Name string `toml:"-"`
}

var profileName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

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
	if len(c.Profiles) == 0 {
		return errors.New("configure at least one [profiles.<name>] member daemon")
	}
	for name, p := range c.Profiles {
		if !profileName.MatchString(name) {
			return fmt.Errorf("profile name %q must use letters, digits, '.', '_' or '-'", name)
		}
		p.Name = name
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
		if p.Bridge == "" || p.RuntimeDir == "" || p.Workspace == "" {
			return fmt.Errorf("profile %q needs bridge, runtime_dir and workspace", name)
		}
		switch p.Permission {
		case "":
			p.Permission = PermissionAsk
		case PermissionAsk, PermissionDeny:
		case "allow_once":
			return fmt.Errorf("profile %q: permission allow_once was removed with the persistent member conversations; use ask (each write needs a one-use approval) or deny", name)
		default:
			return fmt.Errorf("profile %q permission must be ask or deny", name)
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

// BridgeArgs starts the Bridge in ACP v2 mode. When the Bridge has to start
// the member daemon it passes the team tool server as an allowed MCP command.
func (p Profile) BridgeArgs(mcpCommand string) []string {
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
	args = append(args, "--mcp-allow-command", mcpCommand)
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
