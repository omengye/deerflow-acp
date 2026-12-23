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
	"strings"
	"unicode/utf8"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

// Skip the model entirely when an input could carry credentials. Check decoded
// strings too, so JSON escaping cannot hide a marker or a field name.
var sensitive = regexp.MustCompile(`(?i)(?:\{\{(?:secret|credential):|-----BEGIN [A-Z ]*PRIVATE KEY|(?:^|[^a-z0-9])(?:sk-[a-z0-9_-]{12,}|gh[pousr]_[a-z0-9_]{12,}|github_pat_|AKIA[A-Z0-9]{16}|eyJ[a-z0-9_-]{10,}\.)|(?:bearer|basic)\s+\S+|(?:password|passwd|api[_-]?key|access[_-]?key|authorization|client[_-]?secret|[a-z_-]*token|cookie|secret|credential)["'\\\s]*[:=]\s*\S+|--(?:password|token|api-key|secret)\s+\S+|https?://[^/\s"]+:[^/\s"]+@|(?:^|[\\/\s"'])\.(?:env|ssh|aws|kube|netrc|npmrc|gnupg)(?:\b|[\\/]))`)

var secretField = regexp.MustCompile(`(?i)^(?:password|passwd|api[_-]?key|access[_-]?key|authorization|client[_-]?secret|access[_-]?token|refresh[_-]?token|cookie|secrets?|credentials?|private[_-]?key)$`)
var secretAccess = regexp.MustCompile(`(?i)(?:\$env:|\$\{?|process\.env\.|os\.environ\[)[a-z0-9_]*(?:secret|passw|token|api_key|access_key|private_key)|(?:^|[\\/\s"'])(?:\.git[\\/]config|id_rsa|id_ed25519|credentials\.json|shadow|passwd)(?:$|[\s"'])|\.(?:key|p12|pem|pfx)\b`)

func Sensitive(raw []byte) bool {
	if !utf8.Valid(raw) || sensitive.Match(raw) {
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
		if s, ok := t.(string); ok && (sensitive.MatchString(s) || secretField.MatchString(s) || secretAccess.MatchString(s) || strings.ContainsRune(s, 0)) {
			return true
		}
	}
}

var destructive = regexp.MustCompile(`(?i)(?:\b(?:mkfs|diskpart|format-volume|clear-disk|remove-item|rmdir|unlink|shred|shutdown|reboot|reg\s+delete|git\s+(?:clean|reset\s+--hard|push\b.*(?:--force|-f\b))|(?:drop|truncate)\s+(?:database|table)|(?:kubectl|terraform)\s+(?:delete|destroy)|rm|del|chmod|chown|sudo|runas|invoke-expression|iex)\b|-(?:encodedcommand|enc)\s|(?:curl|wget)\b[^|]*\|\s*(?:sh|bash|pwsh))`)

func Eligible(x harness.Session, mode harness.PermissionMode, p harness.PermissionRequest, action harness.PermissionAction) bool {
	approval := x.ApprovalMode
	if approval == "" {
		approval = mode.DefaultApproval()
	}
	if x.TeamControlled() {
		if x.Team == nil || x.Team.PermissionCeiling != harness.ApprovalAuto || x.Team.ReviewOnly() || x.Coordinates() || harness.TeamToolRisk(p, x.CWD, action) != harness.RiskHigh {
			return false
		}
	} else if approval != harness.ApprovalAuto || harness.ToolRisk(p, x.CWD, action) != harness.RiskHigh {
		return false
	}
	if x.Mode == "plan" || x.IsReadOnly() || p.RequiresHuman || p.CredentialScope != nil || p.CredentialTarget != "" || harness.ExplicitApproval(p) || action == harness.PermissionActionAsk || action == harness.PermissionActionDeny {
		return false
	}
	if yes, _ := harness.IsSensitiveWorkspace(x.CWD); yes {
		return false
	}
	switch p.ToolName {
	case "secret_manage", "secret_read", "skill_edit", "delete_path", "set_search_provider", "schedule_manage":
		return false
	}
	if len(p.Arguments) > MaxBytes || Sensitive(p.Arguments) {
		return false
	}
	return true
}

// Do not treat a reference to a local script as the script. Only read bounded
// regular files matching a completed write in the same task and workspace.
var scriptRef = regexp.MustCompile(`(?i)(?:["']([^"'\r\n]+\.(?:m?js|cjs|py|ps1|sh|bat|cmd|vbs|ts))["']|(?:^|[\s(])([^\s"'()]+\.(?:m?js|cjs|py|ps1|sh|bat|cmd|vbs|ts))(?:$|[\s);]))`)
var dynamic = regexp.MustCompile(`(?i)\b(?:import|require)\s*\(`)
var extension = regexp.MustCompile(`(?i)\.(?:m?js|cjs|py|ps1|sh|bat|cmd|vbs|ts)\b`)

func Digest(text string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(text))) }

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

func ReadScript(cwd, rel, want string) (string, bool) {
	if !filepath.IsAbs(cwd) || !filepath.IsLocal(rel) || want == "" {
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
	if err != nil || len(data) > 24<<10 || !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 || Digest(string(data)) != want {
		return "", false
	}
	return string(data), true
}

func OperationFor(x harness.Session, p harness.PermissionRequest, writes map[string]string) (Operation, bool) {
	op := Operation{Tool: p.ToolName, Builtin: p.TrustedBuiltin, Server: p.MCPServer, RemoteTool: p.MCPTool, External: p.ExternalACPParentID != "", Arguments: p.Arguments}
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
	if destructive.MatchString(cmd) {
		return op, false
	}
	if len(invokeVariable.FindAllStringIndex(cmd, 1)) != 0 || indirectCall.MatchString(cmd) {
		if op.External || !p.TrustedBuiltin || fields["cwd"] != nil || fields["working_directory"] != nil {
			return op, false
		}
		var ok bool
		op.Program, ok = programFor(x.CWD, cmd)
		if !ok {
			return op, false
		}
	}
	refs := scriptRef.FindAllStringSubmatch(cmd, -1)
	if len(refs) > 4 || len(refs) != len(extension.FindAllString(cmd, -1)) || len(dynamic.FindAllString(cmd, -1)) > len(refs) {
		return op, false
	}
	for _, ref := range refs {
		// An external ACP process may execute in its own workspace.
		if op.External || !p.TrustedBuiltin || fields["cwd"] != nil || fields["working_directory"] != nil {
			return op, false
		}
		rel, ok := Relative(x.CWD, ref[1]+ref[2])
		if !ok {
			return op, false
		}
		script, ok := ReadScript(x.CWD, rel, writes[rel])
		if !ok || destructive.MatchString(script) || sensitive.MatchString(script) || dynamic.MatchString(script) {
			return op, false
		}
		if op.Scripts == nil {
			op.Scripts = map[string]string{}
		}
		op.Scripts[rel] = script
	}
	return op, true
}
