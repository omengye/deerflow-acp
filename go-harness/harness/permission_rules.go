package harness

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/internal/toolargs"
)

// PermissionAction is the decision produced by a fine-grained PermissionRule.
type PermissionAction string

const (
	PermissionActionDeny  PermissionAction = "deny"
	PermissionActionAsk   PermissionAction = "ask"
	PermissionActionAllow PermissionAction = "allow"
)

const (
	maxPermissionRules       = 256
	maxPermissionPatternSize = 512
)

// PermissionRule matches a tool invocation by tool name (or mcp:<server>/<tool>),
// command prefix/regex, and/or path glob. Evaluation always follows strict
// precedence: Deny > Ask > Allow.
type PermissionRule struct {
	ID             string           `json:"id,omitempty" yaml:"id,omitempty"`
	Action         PermissionAction `json:"action" yaml:"action"`
	Tool           string           `json:"tool,omitempty" yaml:"tool,omitempty"`
	CommandPrefix  string           `json:"command_prefix,omitempty" yaml:"command_prefix,omitempty"`
	CommandPattern string           `json:"command_pattern,omitempty" yaml:"command_pattern,omitempty"`
	PathPattern    string           `json:"path_pattern,omitempty" yaml:"path_pattern,omitempty"`
	Note           string           `json:"note,omitempty" yaml:"note,omitempty"`
}

// PermissionRuleSet is an ordered collection of fine-grained permission rules.
type PermissionRuleSet []PermissionRule

func (r PermissionRule) Validate() error {
	switch r.Action {
	case PermissionActionDeny, PermissionActionAsk, PermissionActionAllow:
	default:
		return fmt.Errorf("invalid permission rule action %q", r.Action)
	}
	if r.Tool == "" && r.CommandPrefix == "" && r.CommandPattern == "" && r.PathPattern == "" {
		return fmt.Errorf("permission rule requires at least one matcher (tool, command_prefix, command_pattern, or path_pattern)")
	}
	for _, field := range []struct {
		name  string
		value string
		limit int
	}{
		{"id", r.ID, 128},
		{"tool", r.Tool, 256},
		{"command_prefix", r.CommandPrefix, 256},
		{"command_pattern", r.CommandPattern, maxPermissionPatternSize},
		{"path_pattern", r.PathPattern, maxPermissionPatternSize},
		{"note", r.Note, 256},
	} {
		if len(field.value) > field.limit || strings.ContainsAny(field.value, "\x00\r\n") {
			return fmt.Errorf("permission rule %s is invalid or too long", field.name)
		}
		if field.value != "" && field.value != strings.TrimSpace(field.value) {
			return fmt.Errorf("permission rule %s must not have leading or trailing whitespace", field.name)
		}
	}
	if r.CommandPattern != "" {
		if _, err := regexp.Compile(r.CommandPattern); err != nil {
			return fmt.Errorf("permission rule command_pattern: %w", err)
		}
	}
	if r.PathPattern != "" {
		if err := validateGlobPattern(r.PathPattern); err != nil {
			return fmt.Errorf("permission rule path_pattern: %w", err)
		}
	}
	return nil
}

func (s PermissionRuleSet) Validate() error {
	if len(s) > maxPermissionRules {
		return fmt.Errorf("permission_rules exceeds maximum of %d rules", maxPermissionRules)
	}
	for i, rule := range s {
		if err := rule.Validate(); err != nil {
			return fmt.Errorf("permission_rules[%d]: %w", i, err)
		}
	}
	return nil
}

// Evaluate applies Deny > Ask > Allow precedence across all rules in the set.
// It returns the winning action, the matching rule, and whether any rule matched.
func (s PermissionRuleSet) Evaluate(req PermissionRequest, workspace string) (PermissionAction, *PermissionRule, bool) {
	if len(s) == 0 {
		return "", nil, false
	}
	cmd, paths, ok := permissionInputs(req)
	if !ok {
		// Ambiguous arguments cannot safely be classified, even by a tool-wide allow.
		return PermissionActionDeny, nil, true
	}
	var documents []DocumentAccess
	// Include every output spelling in restrictions without granting a new
	// path-based allow to channels or other sessions.
	presentation := req.TrustedBuiltin && req.ToolName == "present_files"
	if presentation {
		if files, valid := PresentationPaths(req.Arguments); valid {
			for _, file := range files {
				paths = append(paths, file)
				if rel, ok := OutputRelativePath(workspace, file); ok {
					paths = append(paths, filepath.Join(workspace, ".deerflow", "outputs", rel))
				}
			}
		}
	}
	if shellTool(req.ToolName) && req.TrustedBuiltin {
		documents = req.documentAccesses(true, workspace)
		for _, ref := range documents {
			paths = append(paths, ref.Path)
		}
	}
	for _, targetAction := range []PermissionAction{PermissionActionDeny, PermissionActionAsk, PermissionActionAllow} {
		for i := range s {
			rule := s[i]
			if rule.Action != targetAction {
				continue
			}
			if presentation && targetAction == PermissionActionAllow && rule.PathPattern != "" {
				continue
			}
			if rule.matches(req, cmd.text, paths, workspace) || rule.matchesDocument(documents, workspace) ||
				targetAction != PermissionActionAllow && cmd.restrictionText != "" && rule.matches(req, cmd.restrictionText, paths, workspace) {
				matched := rule
				// Unnamed rules still need an identifiable position in the audit.
				if matched.ID == "" {
					matched.ID = fmt.Sprintf("rule-%d", i+1)
				}
				return targetAction, &matched, true
			}
		}
	}
	return "", nil, false
}

func (r PermissionRule) matches(req PermissionRequest, cmd string, paths []string, workspace string) bool {
	if r.Tool != "" && !matchToolSpec(r.Tool, req) {
		return false
	}
	if r.Action == PermissionActionAllow {
		if hasCompoundShellSyntax(cmd) {
			return false
		}
		// Existing desktop profiles may still contain the old, unbounded
		// Git presets. Constrain those IDs without rewriting user files.
		if r.Tool == "bash" {
			switch {
			case r.ID == "default-allow-git-diff" && r.CommandPrefix == "git diff",
				r.ID == "default-allow-git-log" && r.CommandPrefix == "git log":
				return false
			case r.ID == "default-allow-git-status" && r.CommandPrefix == "git status":
				if cmd != "git status" {
					return false
				}
			}
		}
	}
	if r.CommandPrefix != "" && !matchCommandPrefix(cmd, r.CommandPrefix) {
		return false
	}
	if r.CommandPattern != "" {
		if cmd == "" {
			return false
		}
		re, err := regexp.Compile(r.CommandPattern)
		if err != nil || !re.MatchString(cmd) {
			return false
		}
	}
	if r.PathPattern != "" {
		if len(paths) == 0 {
			return false
		}
		if r.Action == PermissionActionAllow {
			// Every path referenced by an allowed operation must satisfy the rule.
			for _, candidate := range paths {
				if !matchPathGlob(r.PathPattern, candidate, workspace) {
					return false
				}
			}
		} else {
			// For Deny/Ask, any matching target path triggers the rule.
			anyMatch := false
			for _, candidate := range paths {
				if matchPathGlob(r.PathPattern, candidate, workspace) {
					anyMatch = true
					break
				}
			}
			if !anyMatch {
				return false
			}
		}
	}
	return true
}

func matchToolSpec(pattern string, req PermissionRequest) bool {
	if strings.HasPrefix(pattern, "mcp:") {
		if req.MCPServer == "" {
			return false
		}
		spec := strings.TrimPrefix(pattern, "mcp:")
		if spec == "*" {
			return true
		}
		target := req.MCPServer + "/" + req.MCPTool
		if !strings.Contains(spec, "/") {
			return matchWildcard(spec, req.MCPServer)
		}
		return matchWildcard(spec, target)
	}
	return matchWildcard(pattern, req.ToolName)
}

func matchWildcard(pattern, value string) bool {
	if pattern == value {
		return true
	}
	ok, err := path.Match(pattern, value)
	return err == nil && ok
}

func matchCommandPrefix(cmd, prefix string) bool {
	trimmed := strings.TrimSpace(cmd)
	prefix = strings.TrimSpace(prefix)
	if trimmed == "" || prefix == "" || len(trimmed) < len(prefix) {
		return false
	}
	head := trimmed[:len(prefix)]
	if runtime.GOOS == "windows" {
		if !strings.EqualFold(head, prefix) {
			return false
		}
	} else if head != prefix {
		return false
	}
	if len(trimmed) == len(prefix) {
		return true
	}
	next := trimmed[len(prefix)]
	return next == ' ' || next == '\t'
}

// hasCompoundShellSyntax conservatively detects command chaining, piping,
// redirection, or subshell expansion so Allow prefix/regex rules cannot be
// bypassed via "git status && rm -rf /" or PowerShell ";"/subexpressions.
func hasCompoundShellSyntax(cmd string) bool {
	return strings.ContainsAny(cmd, "\r\n;|\x60<>&(){}")
}

func permissionArguments(req PermissionRequest) (string, []string, bool) {
	command, paths, ok := permissionInputs(req)
	return command.text, paths, ok
}

func permissionInputs(req PermissionRequest) (permissionCommand, []string, bool) {
	var command permissionCommand
	if len(req.Arguments) == 0 {
		return command, nil, true
	}
	parse := toolargs.Object
	if req.MCPServer != "" {
		parse = toolargs.MCPObject
	}
	fields, ok := parse(req.Arguments)
	if !ok {
		return command, nil, false
	}
	for _, key := range []string{"command", "cmd", "script"} {
		var value string
		if data, exists := fields[key]; exists && json.Unmarshal(data, &value) == nil && value != "" {
			if command.text != "" {
				return command, nil, false
			}
			command.text = value
		}
	}
	// The host also evaluates restrictions for execute under its bash alias.
	// MCP tools can assign unrelated meanings to fields with these names.
	if req.TrustedBuiltin && req.MCPServer == "" && (req.ToolName == "execute" || req.ToolName == "bash") && (fields["executable"] != nil || fields["args"] != nil) {
		if fields["command"] != nil || fields["cmd"] != nil || fields["script"] != nil || !command.decodeArgv(fields) {
			return permissionCommand{}, nil, false
		}
	}
	var paths []string
	for _, key := range []string{"path", "file_path", "target_path", "source_path", "source", "destination", "dest", "from", "to", "directory", "dir"} {
		var value string
		if data, exists := fields[key]; exists && json.Unmarshal(data, &value) == nil && value != "" {
			paths = append(paths, value)
		}
	}
	return command, paths, true
}

func validateGlobPattern(pattern string) error {
	normalized := normalizeSlash(pattern)
	for _, seg := range strings.Split(normalized, "/") {
		if seg == "**" {
			continue
		}
		if _, err := path.Match(seg, "sample"); err != nil {
			return err
		}
	}
	return nil
}

func normalizeSlash(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	p = strings.TrimPrefix(p, "./")
	if runtime.GOOS == "windows" {
		p = strings.ToLower(p)
	}
	return p
}

func matchPathGlob(pattern, candidate, workspace string) bool {
	normPattern := normalizeSlash(pattern)
	candidates := []string{normalizeSlash(filepath.Clean(candidate))}
	if workspace != "" && !filepath.IsAbs(candidate) {
		joined := filepath.Join(workspace, candidate)
		candidates = append(candidates, normalizeSlash(filepath.Clean(joined)))
	}
	if workspace != "" && filepath.IsAbs(candidate) {
		if rel, err := filepath.Rel(workspace, candidate); err == nil && !strings.HasPrefix(rel, "..") {
			candidates = append(candidates, normalizeSlash(filepath.Clean(rel)))
		}
	}
	for _, item := range candidates {
		if globMatch(normPattern, item) {
			return true
		}
	}
	return false
}

// globMatch supports '*', '?', and '**' across '/'-separated segments.
func globMatch(pattern, target string) bool {
	pSegs := strings.Split(strings.Trim(pattern, "/"), "/")
	tSegs := strings.Split(strings.Trim(target, "/"), "/")
	return matchSegments(pSegs, tSegs)
}

func matchSegments(p, t []string) bool {
	for len(p) > 0 {
		if p[0] == "**" {
			for len(p) > 1 && p[1] == "**" {
				p = p[1:]
			}
			if len(p) == 1 {
				return true
			}
			for i := 0; i <= len(t); i++ {
				if matchSegments(p[1:], t[i:]) {
					return true
				}
			}
			return false
		}
		if len(t) == 0 {
			return false
		}
		ok, err := path.Match(p[0], t[0])
		if err != nil || !ok {
			return false
		}
		p, t = p[1:], t[1:]
	}
	return len(t) == 0
}

// IsSensitiveWorkspace reports whether cwd points to a broad or system-critical
// location (such as a filesystem/drive root, OS system directory, or bare user
// home root) where blanket auto-allow rules should be downgraded to Ask.
// Regular personal project or document subdirectories return false.
func IsSensitiveWorkspace(cwd string) (bool, string) {
	trimmed := strings.TrimSpace(cwd)
	if trimmed == "" {
		return false, ""
	}
	cleaned := filepath.Clean(trimmed)
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil && resolved != "" {
		cleaned = filepath.Clean(resolved)
	}
	// Drive or filesystem root: "/", "C:\", etc.
	if filepath.Dir(cleaned) == cleaned {
		return true, "filesystem or drive root"
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		cleanHome := filepath.Clean(home)
		if resolved, err := filepath.EvalSymlinks(cleanHome); err == nil && resolved != "" {
			cleanHome = filepath.Clean(resolved)
		}
		if sameNormalizedPath(cleaned, cleanHome) {
			return true, "user home root directory"
		}
	}
	norm := normalizeSlash(cleaned)
	if runtime.GOOS == "windows" {
		// Strip drive prefix like "c:".
		noDrive := norm
		if len(noDrive) >= 2 && noDrive[1] == ':' {
			noDrive = noDrive[2:]
		}
		for _, protected := range []string{"/windows", "/program files", "/program files (x86)", "/programdata"} {
			if noDrive == protected || strings.HasPrefix(noDrive, protected+"/") {
				return true, "Windows system directory"
			}
		}
		return false, ""
	}
	for _, protected := range []string{"/etc", "/usr", "/bin", "/sbin", "/var", "/system", "/library"} {
		if norm == protected || strings.HasPrefix(norm, protected+"/") {
			return true, "system directory"
		}
	}
	return false, ""
}

func sameNormalizedPath(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

// A file restriction must also apply to a shell's explicit file operands.
// An allow rule for a file must never authorize the surrounding script.
func (r PermissionRule) matchesDocument(refs []DocumentAccess, cwd string) bool {
	if len(refs) == 0 || r.Action == PermissionActionAllow || r.Tool == "" {
		return false
	}
	write, ok := documentTool(r.Tool)
	if !ok {
		return false
	}
	for _, ref := range refs {
		if ref.Write == write && r.matches(PermissionRequest{ToolName: r.Tool, TrustedBuiltin: true}, "", []string{ref.Path}, cwd) {
			return true
		}
	}
	return false
}
