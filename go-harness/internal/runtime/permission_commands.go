package runtime

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	pr "github.com/omengye/deerflow-acp/go-harness/internal/permissionreview"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
	"github.com/omengye/deerflow-acp/go-harness/internal/toolargs"
)

// CommandView is the only command representation exposed to local settings.
// It is never used for dispatch, replay, matching, or model context.
type CommandView struct {
	Status string `json:"status"`
	Text   string `json:"text,omitempty"`
}

// Only a workspace approval may persist this snapshot. Keep the original
// association private, even when the originating session is later removed.
type approvalCommand struct {
	Run  string      `json:"run,omitempty"`
	Call string      `json:"call,omitempty"`
	View CommandView `json:"view"`
}

const maxDisplayCommand = 16 << 10

var (
	// Match the whole flag, not a prefix. Only argv gives us trusted value
	// boundaries. A shell string with the same markers is hidden as a unit.
	privateArg  = regexp.MustCompile(`(?i)^(-{1,2}(?:p|u|h|headers?|user|proxy-user|password|passwd|passphrase|api[_-]?key|access[_-]?key|secret|client[_-]?secret|auth(?:orization)?|bearer|cookie|token|access[_-]?token|refresh[_-]?token))(?:[=:](.*))?$`)
	privateText = regexp.MustCompile(`(?i)(?:secret|credential|passw(?:or)?d|passphrase|token|api[_-]?key|access[_-]?key|private[_-]?key|connectionstring|cookie|authorization|bearer|session[_-]?id|\bauth\b|(?:^|\s)-{1,2}(?:[hu]|p|headers?|user|proxy-user|key|enc(?:odedcommand)?)(?:\s|=|:|$)|-----BEGIN|(?:^|[\s?&])(?:key|sig|signature|pwd|auth|code)=|(?:^|[\s;&])(?:mysql(?:\.exe)?|mysqldump|redis-cli|sqlcmd|sshpass|docker login|net user|net use|cmdkey|runas)(?:\s|$)|(?:^|\s)-[uHp]\S+:[^\s]+|[a-z]+://[^\s]+%40|\b(?:pwd|auth|key|signature|passwd|sessionid|clientid|pass)\s*[:=]|\b(?:sk-|gh[pousr]_|github_pat_|AKIA|ASIA|xox[baprs]-)[a-z0-9_-]{8,}|\.env\b|\.ssh\b|\.aws\b|\.gnupg\b|\.kube\b|\.netrc\b|\.npmrc\b|\.git[\\/]config|\.(?:pem|key|pfx|p12)\b|id_(?:rsa|ed25519)|\b(?:printenv|export)\s+)`)
	// URLs may carry account names, signed parameters or fragments. Remove
	// the entire URL, even if it is a public address containing an @ sign.
	privateURL        = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://[^\s'"]*[@?#][^\s'"]*`)
	opaqueCommandPart = regexp.MustCompile(`(?i)[a-z0-9_+/=-]{40,}`)
	commandPart       = regexp.MustCompile(`\S+`)
	simpleWord        = regexp.MustCompile(`^[a-zA-Z0-9_./:=@+,-]+$`)
)

func commandTool(name string) bool { return name == "execute" || name == "bash" }

func printableCommand(s string) bool {
	if len(s) > maxDisplayCommand || !utf8.ValidString(s) || strings.ContainsRune(s, utf8.RuneError) {
		return false
	}
	for _, r := range s {
		if r != '\n' && r != '\t' && (!unicode.IsPrint(r) || unicode.In(r, unicode.Cf)) {
			return false
		}
	}
	return true
}

func privateCommand(s string) bool {
	if !printableCommand(s) || secrets.Mask(s) != s || privateText.MatchString(s) {
		return true
	}
	raw, _ := json.Marshal(s)
	return pr.Sensitive(raw)
}

func displayCommand(p harness.PermissionRequest) CommandView {
	hidden := CommandView{Status: "hidden"}
	if !commandTool(p.ToolName) || !p.TrustedBuiltin || p.MCPServer != "" || p.MCPTool != "" || p.ExternalACPParentID != "" ||
		p.CredentialScope != nil || p.CredentialTarget != "" || len(p.Arguments) > 128<<10 || !utf8.Valid(p.Arguments) {
		return hidden
	}
	fields, ok := toolargs.Object(p.Arguments)
	if !ok {
		return hidden
	}
	// Do not project descriptions, environment maps, credential bindings,
	// injected values, file contents, or execution output.
	for name := range fields {
		switch name {
		case "secrets", "secret_out":
		case "command", "description", "timeout":
			if p.ToolName != "bash" {
				return hidden
			}
		case "script", "executable", "args", "timeout_seconds":
			if p.ToolName != "execute" {
				return hidden
			}
		default:
			return hidden
		}
	}
	var text string
	if p.ToolName == "bash" || fields["script"] != nil {
		key := "command"
		if p.ToolName == "execute" {
			key = "script"
		}
		if fields["args"] != nil || fields["executable"] != nil || json.Unmarshal(fields[key], &text) != nil {
			return hidden
		}
		text = strings.ReplaceAll(text, "\r\n", "\n")
		if strings.TrimSpace(text) == "" || privateCommand(text) {
			return hidden
		}
		// Hide a whole opaque token, including any adjoining punctuation.
		// Never reveal either end of a possible key by masking just its middle.
		if opaqueCommandPart.MatchString(text) || privateURL.MatchString(text) {
			text = privateURL.ReplaceAllString(text, "[REDACTED]")
			text = commandPart.ReplaceAllStringFunc(text, func(part string) string {
				if opaqueCommandPart.MatchString(part) {
					return "[REDACTED]"
				}
				return part
			})
			if strings.TrimSpace(text) == "[REDACTED]" || privateCommand(text) {
				return hidden
			}
			return CommandView{Status: "redacted", Text: text}
		}
		return CommandView{Status: "available", Text: text}
	}
	var exe string
	var args []any
	if json.Unmarshal(fields["executable"], &exe) != nil || strings.TrimSpace(exe) == "" || privateCommand(exe) || opaqueCommandPart.MatchString(exe) || privateURL.MatchString(exe) ||
		(fields["args"] != nil && (json.Unmarshal(fields["args"], &args) != nil || args == nil)) {
		return hidden
	}
	words := []string{exe}
	status := "available"
	redactNext := false
	for _, arg := range args {
		s, ok := arg.(string)
		if !ok || !printableCommand(s) {
			return hidden
		}
		switch {
		case redactNext:
			if privateArg.MatchString(s) {
				return hidden
			}
			s = "[REDACTED]"
			redactNext = false
		case privateArg.MatchString(s):
			status = "redacted"
			if at := strings.IndexAny(s, "=:"); at >= 0 {
				s = s[:at+1] + "[REDACTED]"
			} else {
				redactNext = true
			}
		case privateCommand(s):
			return hidden
		case opaqueCommandPart.MatchString(s) || privateURL.MatchString(s):
			status = "redacted"
			s = "[REDACTED]"
		}
		words = append(words, s)
	}
	if redactNext {
		return hidden
	}
	// Quote complex argv using JSON string syntax instead of inventing an
	// executable shell script. Never split or re-parse supplied shell text.
	for i, s := range words {
		if !simpleWord.MatchString(s) {
			raw, _ := json.Marshal(s)
			words[i] = string(raw)
		}
	}
	text = strings.Join(words, " ")
	if len(text) > maxDisplayCommand || secrets.Mask(text) != text {
		return hidden
	}
	return CommandView{Status: status, Text: text}
}

func (v CommandView) checked() CommandView {
	switch v.Status {
	case "available", "redacted":
		if v.Text != "" && printableCommand(v.Text) && secrets.Mask(v.Text) == v.Text {
			return v
		}
		return CommandView{Status: "hidden"}
	case "hidden":
		return CommandView{Status: "hidden"}
	default:
		return CommandView{Status: "unavailable"}
	}
}

func (v CommandView) summary() *CommandView {
	v = v.checked()
	if v.Text != "" {
		line, _, more := strings.Cut(strings.TrimSpace(v.Text), "\n")
		r := []rune(line)
		v.Text = string(r[:min(len(r), 120)])
		if more || len(r) > 120 {
			v.Text += "…"
		}
	}
	return &v
}

func storedCommand(raw string) CommandView {
	var saved approvalCommand
	if raw == "" || json.Unmarshal([]byte(raw), &saved) != nil {
		return CommandView{Status: "unavailable"}
	}
	return saved.View.checked()
}

// Pre-upgrade grants have no request reference. Only recover an exact grant
// from a recorded allowance that matches the same authority-bearing key.
// Do not infer a command from the time, workspace or tool alone. Old context
// with unknown roots/policy simply won't match. Never backfill refresh grants.
func (s *Service) recoverApprovalCommands(ctx context.Context) error {
	db := s.Store.db
	rows, err := db.QueryContext(ctx, `SELECT id,digest FROM harness_workspace_approvals
		WHERE command_info='' AND scope='exact' AND tool IN ('execute','bash')`)
	if err != nil {
		return err
	}
	defer rows.Close()
	missing := map[string]string{}
	for rows.Next() {
		var id string
		var digest []byte
		if err = rows.Scan(&id, &digest); err != nil {
			return err
		}
		missing[string(digest)] = id
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil || len(missing) == 0 {
		return err
	}
	candidates, err := db.QueryContext(ctx, `SELECT i.run_id,i.tool_call_id,i.request,x.config FROM harness_execution_grants g
		JOIN harness_execution_intents i ON i.id=g.intent_id AND i.run_id=g.run_id
		JOIN harness_executions x ON x.run_id=i.run_id
		WHERE g.decision='allow_always' AND g.state='consumed' ORDER BY g.rowid DESC LIMIT 1024`)
	if err != nil {
		return err
	}
	defer candidates.Close()
	found := map[string]string{}
	for candidates.Next() {
		var run, call string
		var request, config []byte
		if err = candidates.Scan(&run, &call, &request, &config); err != nil {
			return err
		}
		var p harness.PermissionRequest
		var x harness.Session
		if decodeExecutionPermission(request, &p) != nil || !commandTool(p.ToolName) || !p.TrustedBuiltin ||
			p.RunID != run || p.ToolCallID != call || json.Unmarshal(config, &x) != nil ||
			p.SessionID != x.ID || x.ID == "" || x.PermissionScope() != "" {
			continue
		}
		key, err := s.workspaceMatchKey(x, p, x.CWD, nil)
		if err != nil || missing[string(key.digest[:])] == "" {
			continue
		}
		// This proves the command, not which occurrence created the grant.
		info, err := json.Marshal(approvalCommand{View: displayCommand(p)})
		if err != nil {
			return err
		}
		found[string(key.digest[:])] = string(info)
		if len(found) == len(missing) {
			break
		}
	}
	if err = errors.Join(candidates.Err(), candidates.Close()); err != nil {
		return err
	}
	for digest, info := range found {
		// Only update the still-existing row. A concurrent revocation wins.
		if _, err = db.ExecContext(ctx, `UPDATE harness_workspace_approvals SET command_info=?
			WHERE id=? AND digest=? AND command_info='' AND scope='exact'`, info, missing[digest], []byte(digest)); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) RememberedCommand(ctx context.Context, id string) (CommandView, error) {
	if s.Store != nil {
		var raw string
		err := s.Store.db.QueryRowContext(ctx, "SELECT command_info FROM harness_workspace_approvals WHERE id=? AND tool IN ('execute','bash')", id).Scan(&raw)
		if err == nil {
			return storedCommand(raw), nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return CommandView{}, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.decisions {
		if c.id == id && commandTool(c.tool) && (c.decision == harness.AllowAlways || c.decision == harness.AllowSecretRefresh) {
			return c.command.checked(), nil
		}
	}
	return CommandView{}, harness.ErrNotFound
}

// Only an existing, unexpired audit row may select a request. An external
// tool, missing intent or mismatched identity must never fall back to chat.
func auditCommand(run, call, tool string, request []byte) CommandView {
	var p harness.PermissionRequest
	if len(request) == 0 || decodeExecutionPermission(request, &p) != nil || p.RunID != run || p.ToolCallID != call || p.ToolName != tool {
		return CommandView{Status: "unavailable"}
	}
	return displayCommand(p)
}

func (s *Store) PermissionAuditCommand(ctx context.Context, seq int64, policy harness.PermissionAuditPolicy) (CommandView, error) {
	var run, call, tool string
	var raw []byte
	var hasBgIntents bool
	_ = s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='harness_background_permission_intents')`).Scan(&hasBgIntents)
	query := `SELECT a.run_id,a.call_id,a.tool,i.request FROM harness_permission_audit_logs a
	LEFT JOIN harness_execution_intents i ON i.run_id=a.run_id AND i.tool_call_id=a.call_id
	WHERE a.seq=? AND a.tool IN ('execute','bash') AND a.at_ms>=?`
	if hasBgIntents {
		query = `SELECT a.run_id,a.call_id,a.tool,COALESCE(i.request,b.request) FROM harness_permission_audit_logs a
	LEFT JOIN harness_execution_intents i ON i.run_id=a.run_id AND i.tool_call_id=a.call_id
	LEFT JOIN harness_background_permission_intents b ON b.task_id=a.run_id AND b.tool_call_id=a.call_id
	WHERE a.seq=? AND a.tool IN ('execute','bash') AND a.at_ms>=?`
	}
	err := s.db.QueryRowContext(ctx, query, seq, time.Now().UTC().AddDate(0, 0, -policy.Days).UnixMilli()).Scan(&run, &call, &tool, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return CommandView{}, harness.ErrNotFound
	}
	if err != nil {
		return CommandView{}, err
	}
	return auditCommand(run, call, tool, raw), nil
}
