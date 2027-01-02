package harness

import (
	"fmt"
	"time"
)

var ErrMCPLaunchDenied = fmt.Errorf("%w: MCP launch is not authorized", ErrPermissionDenied)

// MCPSetupError exposes only the server label and the failed setup phase.
type MCPSetupError struct {
	Server string
	Phase  string
}

func (e *MCPSetupError) Error() string { return "MCP 服务器 " + e.Server + " " + e.Phase + "失败" }

// MCPServer is session-scoped connection intent. Env and Headers are credentials
// and must not be persisted in ordinary history, sent to models, or logged.
type MCPServer struct {
	Name      string            `json:"name" yaml:"name"`
	Transport string            `json:"transport" yaml:"transport"`
	Command   string            `json:"command,omitempty" yaml:"command,omitempty"`
	Args      []string          `json:"args,omitempty" yaml:"args,omitempty"`
	Env       map[string]string `json:"env,omitempty" yaml:"env,omitempty"`
	URL       string            `json:"url,omitempty" yaml:"url,omitempty"`
	Headers   map[string]string `json:"headers,omitempty" yaml:"headers,omitempty"`
	// These options are authority supplied only by an explicitly configured host recipe.
	Startup            string `json:"startup,omitempty" yaml:"startup,omitempty"`
	Description        string `json:"description,omitempty" yaml:"description,omitempty"`
	IdleTimeoutSeconds int    `json:"idle_timeout_seconds,omitempty" yaml:"idle_timeout_seconds,omitempty"`
}

// HostMCPRecipe is explicit host authority for one exact workspace. The host
// owns its transports until SDK Close. It never expands client MCP policy.
// Secrets belong only in this host configuration, never execution snapshots.
type HostMCPRecipe struct {
	ID               string      `json:"id" yaml:"id"`
	Workspace        string      `json:"workspace" yaml:"workspace"`
	Servers          []MCPServer `json:"servers" yaml:"servers"`
	RestoreOnRestart bool        `json:"restore_on_restart" yaml:"restore_on_restart"`
}

// MCPPolicy authorizes process startup and optional outbound network transports.
// An empty AllowedCommands list denies all stdio process startup. Each entry
// must be an absolute path to a trusted executable; this is not an OS sandbox.
type MCPPolicy struct {
	ToolExposure       string // auto (default) or full
	AllowedCommands    []string
	AllowedURLPrefixes []string
	AllowHTTP          bool
	AllowSSE           bool
	ConnectTimeout     time.Duration
	CallTimeout        time.Duration
	CloseTimeout       time.Duration
	MaxServers         int // Zero leaves the server count unrestricted.
	MaxTools           int
	MaxToolPages       int
	MaxResultChars     int
}
