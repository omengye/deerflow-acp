package mcp

import (
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"unicode"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/session"
)

func pathKey(path string) string {
	if runtime.GOOS == "windows" {
		return strings.ToLower(path)
	}
	return path
}
func executable(command string) (string, os.FileInfo, error) {
	if !filepath.IsAbs(command) {
		return "", nil, fmt.Errorf("absolute command required")
	}
	real, err := filepath.EvalSymlinks(filepath.Clean(command))
	if err != nil {
		return "", nil, err
	}
	info, err := os.Stat(real)
	if err != nil {
		return "", nil, err
	}
	if !info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm()&0111 == 0) {
		return "", nil, fmt.Errorf("regular executable required")
	}
	// Windows Stat defers loading the file ID. Capture it before an installer
	// can replace this path, even when size and timestamps are preserved.
	if runtime.GOOS == "windows" && !os.SameFile(info, info) {
		return "", nil, fmt.Errorf("cannot identify executable")
	}
	return real, info, nil
}

func invalid(message string) error { return fmt.Errorf("%w: MCP %s", harness.ErrInvalidInput, message) }

type preparedServers struct {
	Servers        []harness.MCPServer
	DesktopTargets map[string]string `json:",omitempty"`
}

func (m *Manager) prepare(cwd string, servers []harness.MCPServer) (*preparedServers, string, error) {
	if m.policy.MaxServers > 0 && len(servers) > m.policy.MaxServers {
		return nil, "", invalid("server count exceeds configured limit")
	}
	realCWD, err := session.NormalizeWorkspace(cwd)
	if err != nil {
		return nil, "", invalid("workspace is invalid")
	}
	seen := make(map[string]bool, len(servers))
	out := make([]harness.MCPServer, 0, len(servers))
	var desktopGrants map[string]desktopGrant
	if len(servers) != 0 && m.desktop != nil {
		// Missing or unreadable desktop definitions confer no authority.
		desktopGrants, _ = m.desktop.grants()
	}
	targets := make(map[string]string)
	for _, in := range servers {
		if !m.hostOnly && (in.Startup != "" || in.Description != "" || in.IdleTimeoutSeconds != 0) {
			return nil, "", invalid("startup options require a host recipe")
		}
		s := in
		s.Args = slices.Clone(in.Args)
		s.Env = maps.Clone(in.Env)
		s.Headers = maps.Clone(in.Headers)
		if s.Name == "" || len(s.Name) > 128 || strings.IndexFunc(s.Name, unicode.IsControl) >= 0 {
			return nil, "", invalid("server name is invalid")
		}
		if seen[s.Name] {
			return nil, "", invalid("server names must be unique")
		}
		seen[s.Name] = true
		if s.Transport == "" {
			s.Transport = "stdio"
		}
		if len(s.Args) > 256 || len(s.Env) > 128 || len(s.Headers) > 64 {
			return nil, "", invalid("configuration exceeds configured bounds")
		}
		for _, arg := range s.Args {
			if len(arg) > 64<<10 || strings.ContainsRune(arg, 0) {
				return nil, "", invalid("command argument is invalid")
			}
		}
		for k, v := range s.Env {
			if k == "" || strings.ContainsAny(k, "=\x00") || strings.ContainsRune(v, 0) || len(k) > 256 || len(v) > 64<<10 {
				return nil, "", invalid("environment entry is invalid")
			}
		}
		headers := make(map[string]string, len(s.Headers))
		for k, v := range s.Headers {
			if err := addHeader(headers, k, v); err != nil {
				return nil, "", err
			}
		}
		s.Headers = headers
		switch s.Transport {
		case "stdio":
			if s.URL != "" || len(s.Headers) > 0 {
				return nil, "", invalid("stdio configuration cannot contain URL or headers")
			}
			if grant, ok := desktopGrants[s.Name]; ok && grant.matches(s) {
				s.Command = filepath.Clean(s.Command)
				targets[s.Name] = grant.target
				break
			}
			real, info, err := executable(s.Command)
			trusted := m.allowed[pathKey(real)]
			if err != nil || trusted == nil || !os.SameFile(trusted, info) {
				return nil, "", harness.ErrMCPLaunchDenied
			}
			s.Command = real
		case "http", "sse":
			if s.Command != "" || len(s.Args) > 0 || len(s.Env) > 0 {
				return nil, "", invalid("network configuration cannot contain command or environment")
			}
			if !validEndpointURL(s.URL) {
				return nil, "", invalid("endpoint must be an absolute HTTP(S) URL without userinfo or fragment")
			}
			if grant, ok := desktopGrants[s.Name]; ok && grant.matches(s) {
				targets[s.Name] = "" // A saved remote service has no executable target.
			} else if s.Transport == "http" && !m.policy.AllowHTTP && !matchURLPrefix(m.allowedURLs, s.URL) || s.Transport == "sse" && !m.policy.AllowSSE {
				if m.desktop != nil || s.Transport == "http" && len(m.allowedURLs) > 0 {
					return nil, "", harness.ErrMCPLaunchDenied
				}
				return nil, "", fmt.Errorf("%w: MCP network transport is disabled", harness.ErrPermissionDenied)
			}
		default:
			return nil, "", invalid("transport must be stdio, http or sse")
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return &preparedServers{Servers: out, DesktopTargets: targets}, realCWD, nil
}

type urlPrefix struct {
	scheme string
	host   string
	port   string
	path   string
}

func parseURLPrefix(raw string) (urlPrefix, error) {
	if raw == "" || strings.ContainsAny(raw, " \t\r\n\x00\\#?") {
		return urlPrefix{}, fmt.Errorf("MCP URL prefix is invalid")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return urlPrefix{}, fmt.Errorf("MCP URL prefix must be an absolute HTTP(S) URL without credentials, query or fragment")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return urlPrefix{}, fmt.Errorf("MCP URL prefix must use http or https")
	}
	if hasUnsafePath(u) {
		return urlPrefix{}, fmt.Errorf("MCP URL prefix contains an unsafe path segment")
	}
	port := u.Port()
	if port == "" {
		if scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	path := strings.TrimRight(u.EscapedPath(), "/")
	return urlPrefix{scheme: scheme, host: strings.ToLower(u.Hostname()), port: port, path: path}, nil
}

func matchURLPrefix(prefixes []urlPrefix, raw string) bool {
	if len(prefixes) == 0 || strings.ContainsAny(raw, "\\\r\n\x00") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || hasUnsafePath(u) {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	port := u.Port()
	if port == "" {
		if scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	host := strings.ToLower(u.Hostname())
	targetPath := strings.TrimRight(u.EscapedPath(), "/")
	for _, p := range prefixes {
		if scheme != p.scheme || host != p.host || port != p.port {
			continue
		}
		if p.path == "" || targetPath == p.path || strings.HasPrefix(targetPath, p.path+"/") {
			return true
		}
	}
	return false
}

func hasUnsafePath(u *url.URL) bool {
	if strings.Contains(u.Path, "\\") {
		return true
	}
	escaped := strings.ToLower(u.EscapedPath())
	if strings.Contains(escaped, "%2e") || strings.Contains(escaped, "%2f") || strings.Contains(escaped, "%5c") {
		return true
	}
	for _, seg := range strings.Split(u.Path, "/") {
		if seg == ".." || seg == "." {
			return true
		}
	}
	return false
}

func validEndpointURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Hostname() != "" && (u.Scheme == "http" || u.Scheme == "https") && u.User == nil && !strings.Contains(raw, "#")
}

func addHeader(headers map[string]string, key, value string) error {
	if !validHeaderName(key) || strings.ContainsAny(value, "\r\n\x00") || len(value) > 64<<10 {
		return invalid("header entry is invalid")
	}
	name := http.CanonicalHeaderKey(key)
	if _, ok := headers[name]; ok {
		return invalid("duplicate header name")
	}
	switch name {
	case "Host", "Content-Length", "Connection", "Transfer-Encoding", "Upgrade", "Mcp-Session-Id", "Mcp-Protocol-Version":
		return invalid("reserved transport header")
	}
	headers[name] = value
	return nil
}

func validHeaderName(name string) bool {
	if name == "" || len(name) > 256 {
		return false
	}
	for _, c := range name {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("!#$%&'*+-.^_`|~", c)) {
			return false
		}
	}
	return true
}

// Deliberately do not inherit arbitrary host environment: model provider keys
// and credentials belonging to another MCP server must not reach this process.
func processEnv(overrides map[string]string) []string {
	values := make(map[string]string)
	for _, key := range []string{"PATH", "PATHEXT", "HOME", "USERPROFILE", "SystemRoot", "WINDIR", "TEMP", "TMP", "LOCALAPPDATA", "APPDATA"} {
		if v, ok := os.LookupEnv(key); ok {
			values[key] = v
		}
	}
	for k, v := range overrides {
		if runtime.GOOS == "windows" {
			for old := range values {
				if strings.EqualFold(old, k) {
					delete(values, old)
				}
			}
		}
		values[k] = v
	}
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	result := make([]string, 0, len(keys))
	for _, k := range keys {
		result = append(result, k+"="+values[k])
	}
	return result
}
