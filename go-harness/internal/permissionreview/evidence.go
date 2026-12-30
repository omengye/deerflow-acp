package permissionreview

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

// Skip the model entirely when an input could carry credentials. Check decoded
// strings too, so JSON escaping cannot hide a marker or a field name.
var sensitive = regexp.MustCompile(`(?i)(?:\{\{(?:secret|credential):|-----BEGIN [A-Z ]*PRIVATE KEY|(?:^|[^a-z0-9])(?:sk-[a-z0-9_-]{12,}|gh[pousr]_[a-z0-9_]{12,}|github_pat_|AKIA[A-Z0-9]{16}|eyJ[a-z0-9_-]{10,}\.)|(?:bearer|basic)\s+\S+|(?:password|passwd|api[_-]?key|access[_-]?key|authorization|client[_-]?secret|[a-z_-]*token|cookie|secret|credential)["'\\\s]*[:=]\s*\S+|--(?:password|token|api-key|secret)\s+\S+|https?://[^/\s"]+:[^/\s"]+@|(?:^|[\\/\s"'])\.(?:env|ssh|aws|kube|netrc|npmrc|gnupg)(?:\b|[\\/]))`)

var secretField = regexp.MustCompile(`(?i)^(?:password|passwd|api[_-]?key|access[_-]?key|authorization|client[_-]?secret|access[_-]?token|refresh[_-]?token|cookie|secrets?|credentials?|private[_-]?key)$`)
var secretAccess = regexp.MustCompile(`(?i)(?:\$env:|\$\{?|process\.env\.|os\.environ\[)[a-z0-9_]*(?:secret|passw|token|api_key|access_key|private_key)|(?:^|[\\/\s"'])(?:\.git[\\/]config|id_rsa|id_ed25519|credentials\.json|shadow|passwd)(?:$|[\s"'])|(?:^|[^$a-z0-9_])[a-z0-9_*-]*\.key\b|\.(?:p12|pem|pfx)\b`)

// known_hosts stores public host-key fingerprints for MITM verification, not
// private keys or credentials. Exempt only read-like references; mutating
// known_hosts, bare .ssh directories, .ssh/config, and private keys stay sensitive.
var (
	sshKnownHostsRef     = regexp.MustCompile(`(?i)(^|[\\/\s"'=])\.ssh[\\/]known_hosts\b`)
	sshKnownHostsJSONRef = regexp.MustCompile(`(?i)(^|[\\/\s"'=])\.ssh(?:/|\\{1,2})known_hosts\b`)
	sshKnownHostsWrite   = regexp.MustCompile(`(?i)(?:>|>>|\b(?:tee|set-content|add-content|out-file|copy-item|move-item|remove-item|rm|del|cp|mv|truncate)\b[^\r\n;|&]*\.ssh(?:/|\\{1,2})known_hosts\b|\.ssh(?:/|\\{1,2})known_hosts\b[^\r\n;|&]*(?:\.write_(?:text|bytes)|writeFile|appendFile|truncate|unlink|remove|['"][wa+])|open\s*\([^\r\n;]*\.ssh(?:/|\\{1,2})known_hosts\b[^\r\n;]*['"][wa+])`)
)

func hasSensitiveContent(s string) bool {
	if !sensitive.MatchString(s) {
		return false
	}
	if !sshKnownHostsRef.MatchString(s) || sshKnownHostsWrite.MatchString(s) {
		return true
	}
	masked := sshKnownHostsRef.ReplaceAllString(s, "${1}_ssh_known_hosts_")
	return sensitive.MatchString(masked)
}

func hasSensitiveJSONBytes(raw []byte) bool {
	if !sensitive.Match(raw) {
		return false
	}
	if !sshKnownHostsJSONRef.Match(raw) || sshKnownHostsWrite.Match(raw) {
		return true
	}
	masked := sshKnownHostsJSONRef.ReplaceAll(raw, []byte("${1}_ssh_known_hosts_"))
	return sensitive.Match(masked)
}

func mutatesKnownHosts(raw json.RawMessage) bool {
	if sshKnownHostsJSONRef.Match(raw) {
		return true
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	for {
		t, err := d.Token()
		if err == io.EOF {
			return false
		}
		if err != nil {
			return true
		}
		if s, ok := t.(string); ok && sshKnownHostsRef.MatchString(s) {
			return true
		}
	}
}

func Sensitive(raw []byte) bool {
	if !utf8.Valid(raw) || hasSensitiveJSONBytes(raw) {
		return true
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	for {
		t, err := d.Token()
		if err == io.EOF {
			return false
		}
		if err != nil {
			return true
		}
		if s, ok := t.(string); ok && (hasSensitiveContent(s) || secretField.MatchString(s) || secretAccess.MatchString(s) || strings.ContainsRune(s, 0)) {
			return true
		}
	}
}

var destructive = regexp.MustCompile(`(?i)(?:\b(?:mkfs|diskpart|format-volume|clear-disk|remove-item|rmdir|unlink|shred|shutdown|reboot|reg\s+delete|git\s+(?:clean|reset\s+--hard|push\b.*(?:--force|-f\b))|(?:drop|truncate)\s+(?:database|table)|(?:kubectl|terraform)\s+(?:delete|destroy)|rm|del|chmod|chown|sudo|runas|invoke-expression|iex)\b|-(?:encodedcommand|enc)\s|(?:curl|wget)\b[^|]*\|\s*(?:sh|bash|pwsh))`)

// Python uses `del` to remove variables or container entries, not files.
var destructivePython = regexp.MustCompile(`(?i)(?:\b(?:mkfs|diskpart|format-volume|clear-disk|remove-item|rmdir|unlink|shred|shutdown|reboot|reg\s+delete|git\s+(?:clean|reset\s+--hard|push\b.*(?:--force|-f\b))|(?:drop|truncate)\s+(?:database|table)|(?:kubectl|terraform)\s+(?:delete|destroy)|rm|chmod|chown|sudo|runas|invoke-expression|iex)\b|-(?:encodedcommand|enc)\s|(?:curl|wget)\b[^|]*\|\s*(?:sh|bash|pwsh))`)

func hasDestructiveScript(ext, script string) bool {
	if strings.EqualFold(ext, ".py") {
		return destructivePython.MatchString(script)
	}
	return destructive.MatchString(script)
}

func validDesktopWorkspaceDelete(cwd string, raw json.RawMessage) bool {
	if !filepath.IsAbs(cwd) || mutatesKnownHosts(raw) {
		return false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return false
	}
	var target string
	if json.Unmarshal(fields["path"], &target) != nil || strings.TrimSpace(target) == "" {
		return false
	}
	rel, ok := Relative(cwd, target)
	if !ok || rel == "" || rel == "." || sensitive.MatchString(rel) || secretAccess.MatchString(rel) {
		return false
	}
	for _, seg := range strings.Split(filepath.ToSlash(rel), "/") {
		lower := strings.ToLower(seg)
		if lower == ".git" || lower == ".deerflow" || lower == ".ssh" || lower == ".env" || strings.HasPrefix(lower, ".env.") {
			return false
		}
	}
	if parent := filepath.Dir(rel); parent != "." && !harness.RealDirUnder(cwd, parent) {
		return false
	}
	return true
}

func Eligible(x harness.Session, mode harness.PermissionMode, p harness.PermissionRequest, action harness.PermissionAction) bool {
	if x.EffectiveApproval(mode) != harness.ApprovalAuto || x.ToolRisk(p, action) != harness.RiskHigh {
		return false
	}
	if x.TeamControlled() && (x.Team == nil || x.Team.ReviewOnly() || x.Coordinates()) {
		return false
	}
	if x.Mode == "plan" || x.IsReadOnly() || p.RequiresHuman || p.CredentialScope != nil || p.CredentialTarget != "" || harness.ExplicitApproval(p) || action == harness.PermissionActionAsk || action == harness.PermissionActionDeny {
		return false
	}
	if yes, _ := harness.IsSensitiveWorkspace(x.CWD); yes {
		return false
	}
	switch p.ToolName {
	case "secret_manage", "secret_read", "skill_edit", "set_search_provider", "schedule_manage":
		return false
	case "delete_path":
		if !p.TrustedBuiltin || p.MCPServer != "" || p.ExternalACPParentID != "" ||
			!x.DesktopAuto || x.TeamControlled() || x.PermissionScope() != "" || x.BotChannel != nil || x.AutomationScope != "" ||
			!validDesktopWorkspaceDelete(x.CWD, p.Arguments) {
			return false
		}
	case "write_file", "edit_file", "str_replace", "move_path":
		if mutatesKnownHosts(p.Arguments) {
			return false
		}
	}
	if len(p.Arguments) > MaxBytes || Sensitive(p.Arguments) {
		return false
	}
	return true
}

// Executable script extensions. TypeScript declaration files (.d.ts, .d.mts,
// .d.cts) are type metadata and are filtered out by findScriptExtMatches.
const scriptExt = `\.(?:m?js|cjs|py|ps1|sh|bat|cmd|vbs|m?ts|cts)\b`

var extension = regexp.MustCompile(`(?i)` + scriptExt)

func isDeclarationExtMatch(s string, start, end int) bool {
	if start < 2 || !strings.EqualFold(s[start-2:start], ".d") {
		return false
	}
	switch strings.ToLower(s[start:end]) {
	case ".ts", ".mts", ".cts":
		return true
	}
	return false
}

func findScriptExtMatches(s string) [][]int {
	raw := extension.FindAllStringIndex(s, -1)
	if len(raw) == 0 {
		return nil
	}
	out := raw[:0]
	for _, m := range raw {
		if isDeclarationExtMatch(s, m[0], m[1]) {
			continue
		}
		out = append(out, m)
	}
	return out
}

func hasExecutableScriptExt(s string) bool {
	return len(findScriptExtMatches(s)) > 0
}

func Digest(text string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(text))) }

func ReferencesScript(raw json.RawMessage) bool { return hasExecutableScriptExt(string(raw)) }

// ReadVersion accepts both native read_file formats. A ranged or masked result
// cannot establish evidence for bytes the agent never saw.
func ReadVersion(result []harness.Content) string {
	if len(result) != 1 || result[0].Type != "text" {
		return ""
	}
	var read struct {
		Version, Content string
		Truncated        bool
		Offset           int
		NextOffset       int `json:"next_offset"`
	}
	if json.Unmarshal([]byte(result[0].Text), &read) != nil || read.Truncated ||
		read.Offset != 0 || read.NextOffset != 0 || read.Content == "" ||
		len(read.Content) > 24<<10 || Digest(read.Content) != read.Version {
		return ""
	}
	return read.Version
}

func Relative(root, name string) (string, bool) {
	if strings.HasPrefix(strings.ToLower(name), "file:") {
		u, err := url.Parse(name)
		if err != nil || u.Host != "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path == "" {
			return "", false
		}
		name = u.Path
		if runtime.GOOS == "windows" {
			name = strings.TrimPrefix(name, "/")
		}
	}
	name = filepath.FromSlash(name)
	if filepath.IsAbs(name) {
		rel, err := filepath.Rel(root, name)
		if err != nil {
			return "", false
		}
		name = rel
	}
	name = filepath.Clean(name)
	return name, filepath.IsLocal(name) && name != "." && !sensitive.MatchString(name)
}

// ReadWorkspaceScript reads a bounded regular UTF-8 file inside cwd via
// os.OpenRoot, rejecting symlinks, non-regular files, sensitive paths, NUL
// bytes and files larger than 24 KiB.
func ReadWorkspaceScript(cwd, rel string) (string, bool) {
	if !filepath.IsAbs(cwd) || !filepath.IsLocal(rel) || sensitive.MatchString(rel) || secretAccess.MatchString(rel) {
		return "", false
	}
	root, err := os.OpenRoot(cwd)
	if err != nil {
		return "", false
	}
	defer root.Close()
	info, err := root.Lstat(rel)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 24<<10 {
		return "", false
	}
	f, err := root.Open(rel)
	if err != nil {
		return "", false
	}
	defer f.Close()
	current, err := f.Stat()
	if err != nil || !os.SameFile(info, current) {
		return "", false
	}
	data, err := io.ReadAll(io.LimitReader(f, (24<<10)+1))
	if err != nil || len(data) > 24<<10 || !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return "", false
	}
	return string(data), true
}

func ReadScript(cwd, rel, want string) (string, bool) {
	if want == "" {
		return "", false
	}
	data, ok := ReadWorkspaceScript(cwd, rel)
	if !ok || Digest(data) != want {
		return "", false
	}
	return data, true
}

// OperationOptions controls optional host-authorized evidence sources.
// Default options keep script evidence strictly receipt-bound to writes.
type OperationOptions struct {
	AllowWorkspaceScripts bool
	// AllowRead applies the host's read_file rules to each workspace file
	// before loading evidence, including nested and indirect references.
	AllowRead func(relative string) bool
}

func OperationFor(x harness.Session, p harness.PermissionRequest, writes map[string]string) (Operation, bool) {
	return OperationForWithOptions(x, p, writes, OperationOptions{})
}

func OperationForWithOptions(x harness.Session, p harness.PermissionRequest, writes map[string]string, opts OperationOptions) (Operation, bool) {
	op := Operation{Tool: p.ToolName, Builtin: p.TrustedBuiltin, Server: p.MCPServer, RemoteTool: p.MCPTool, External: p.ExternalACPParentID != "", Arguments: p.Arguments}
	if !op.Builtin && !op.External && op.Server != "" && op.RemoteTool != "" {
		op.MCPInfo = p.MCPReviewInfo
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(p.Arguments, &fields) != nil || fields == nil {
		return op, false
	}
	if op.External && len(fields) == 0 {
		return op, false
	}
	if p.ToolName == "move_path" && string(fields["overwrite"]) == "true" {
		return op, false
	}
	if p.ToolName == "delete_path" && !validDesktopWorkspaceDelete(x.CWD, p.Arguments) {
		return op, false
	}
	var values []string
	for _, field := range []string{"command", "cmd", "script", "executable", "code", "args", "arguments"} {
		raw, ok := fields[field]
		if !ok {
			continue
		}
		var s string
		if json.Unmarshal(raw, &s) == nil {
			values = append(values, s)
			continue
		}
		var v []string
		if json.Unmarshal(raw, &v) == nil {
			values = append(values, v...)
		}
	}
	cmd := strings.Join(values, " ")
	// Only the native script form has shell syntax. Never reinterpret argv,
	// MCP data or external ACP requests as trusted PowerShell commands.
	shell := len(values) == 1 && op.Builtin && !op.External && op.Server == "" &&
		(p.ToolName == "execute" && fields["script"] != nil || p.ToolName == "bash" && fields["command"] != nil)
	if shell && p.ToolName == "execute" {
		cmd = harness.ShellReviewText(cmd)
		var ok bool
		cmd, ok = projectSelfContainedPythonHerePipes(cmd)
		if !ok {
			return op, false
		}
	}
	if destructive.MatchString(cmd) || shell && dynamicExec.MatchString(cmd) {
		return op, false
	}
	if shell && p.ToolName == "execute" {
		cmd = editOperands(cmd)
	}
	if len(invokeVariable.FindAllStringIndex(cmd, 1)) != 0 || indirectCall.MatchString(cmd) {
		if !shell || fields["cwd"] != nil || fields["working_directory"] != nil || (readsContent.MatchString(cmd) && changeDir.MatchString(cmd)) {
			return op, false
		}
		var ok bool
		op.Program, ok = programFor(x.CWD, cmd, opts)
		if !ok {
			return op, false
		}
	}
	if !hasExecutableScriptExt(cmd) && !dynamic.MatchString(cmd) && !(opts.AllowWorkspaceScripts && shell && hasRustcSourceRef(cmd)) {
		return op, true
	}
	if op.External || !op.Builtin || op.Server != "" || fields["cwd"] != nil || fields["working_directory"] != nil {
		return op, false
	}
	var ok bool
	op.Scripts, ok = scriptEvidence(x.CWD, cmd, shell, writes, opts)
	return op, ok
}

var (
	pythonExeName         = regexp.MustCompile(`^python[\d.]*$`)
	pythonHereNestedShell = regexp.MustCompile(`(?i)\b(?:cmd(?:\.exe)?\s+/[^\r\n]*?[ck]|powershell|pwsh|bash|sh)\b`)
)

func isSafePythonStdinStage(st harness.ShellCommand) bool {
	if st.Uncertain || st.AssignVar != "" || len(st.Redirects) > 0 || st.NameToken == nil {
		return false
	}
	if strings.HasPrefix(st.NameToken.Value, "$") || !pythonExeName.MatchString(st.Name) {
		return false
	}
	if len(st.Args) == 0 {
		return false
	}
	last := st.Args[len(st.Args)-1]
	if last.Kind != harness.ShellTokWord || last.Value != "-" {
		return false
	}
	for i := 0; i < len(st.Args)-1; i++ {
		a := st.Args[i]
		if a.Kind != harness.ShellTokWord || a.Quote != 0 {
			return false
		}
		switch a.Raw {
		case "-u", "-B", "-E", "-I", "-O", "-s", "-S":
		case "-X":
			if i+1 >= len(st.Args)-1 || st.Args[i+1].Kind != harness.ShellTokWord || st.Args[i+1].Value != "utf8" {
				return false
			}
			i++
		default:
			return false
		}
	}
	return true
}

// projectSelfContainedPythonHerePipes validates single-quoted literal
// here-strings piped directly into `python -` (whose full source is already
// visible in op.Arguments) and replaces only the validated here-string span
// for local shell inspection. Expandable @"..."@ blocks, non-Python targets,
// nested shells, and references to unpinned local scripts stay rejected.
func projectSelfContainedPythonHerePipes(cmd string) (string, bool) {
	if !herePipe.MatchString(cmd) {
		return cmd, true
	}
	prog := harness.ParseShell(cmd)
	if prog.Uncertain {
		return "", false
	}
	type editSpan struct{ start, end int }
	var edits []editSpan
	for _, pipe := range prog.Pipelines {
		if !herePipe.MatchString(pipe.Raw) {
			continue
		}
		if pipe.AfterUncertainBoundary || len(pipe.Stages) < 2 {
			return "", false
		}
		st0 := pipe.Stages[0]
		if st0.Uncertain || len(st0.Tokens) != 1 || st0.Tokens[0].Kind != harness.ShellTokHereString {
			return "", false
		}
		hs := st0.Tokens[0]
		if hs.Quote != '\'' || len(hs.Value) > 16<<10 || !strings.HasSuffix(hs.Raw, "'@") {
			return "", false
		}
		if !isSafePythonStdinStage(pipe.Stages[1]) {
			return "", false
		}
		for _, tail := range pipe.Stages[2:] {
			if safe, _ := isSafeReadOnlyFilterStage(tail); !safe {
				return "", false
			}
		}
		body := hs.Value
		if hasSensitiveContent(body) || secretAccess.MatchString(body) || destructivePython.MatchString(body) ||
			hasPythonDynamicImport(body) || hasExecutableScriptExt(body) || pythonHereNestedShell.MatchString(body) {
			return "", false
		}
		edits = append(edits, editSpan{start: hs.Start, end: hs.End})
	}
	if len(edits) == 0 {
		return "", false
	}
	sort.Slice(edits, func(i, j int) bool { return edits[i].start < edits[j].start })
	var out strings.Builder
	pos := 0
	for _, e := range edits {
		if e.start < pos || e.end > len(cmd) || e.start > e.end {
			return "", false
		}
		out.WriteString(cmd[pos:e.start])
		out.WriteString("'python_stdin'")
		pos = e.end
	}
	out.WriteString(cmd[pos:])
	projected := out.String()
	if herePipe.MatchString(projected) {
		return "", false
	}
	return projected, true
}
