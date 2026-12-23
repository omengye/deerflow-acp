package deerflow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/channels"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
	"github.com/omengye/deerflow-acp/go-harness/internal/toolargs"
)

// The identifier authorizes no effects. It selects one immutable review,
// including when several pending calls have identical arguments.
func commandReviewID(d channels.Dispatch, state harness.ExecutionState, p harness.ExecutionInteraction) string {
	data, _ := json.Marshal([]any{d.Instance, d.Account, d.Conversation, d.Sender, d.Workspace, d.Revision, state.SessionID, state.RunID, state.Version, p.ID, p.Version, p.ConfigVersion, p.ArgumentsDigest})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:6])
}

// A match prevents exporting command text. An ordinary URL or a public
// certificate fingerprint can match even when the call uses no credentials.
var privateCommandText = regexp.MustCompile(`(?i)(?:secret|credential|passw(?:or)?d|passphrase|token|api[_-]?key|access[_-]?key|private[_-]?key|\bauth(?:orization)?\b|bearer|cookie|session[_-]?id|connectionstring|[a-z][a-z0-9+.-]*://|[a-z0-9_+=-]{36,}|-----BEGIN|\b(?:sk-|gh[pousr]_|github_pat_|AKIA|ASIA|xox[baprs]-)[a-z0-9_-]{8,}|\.env\b|\.ssh\b|\.aws\b|\.gnupg\b|\.kube\b|\.netrc\b|\.npmrc\b|\.git[\\/]config|\.(?:pem|key|pfx|p12)\b|id_(?:rsa|ed25519|ecdsa)|\$env:|printenv|\bexport\s+|--?(?:headers?|password|user|key|proxy-user)\b|(?:^|\s)-(?:H|u|p)\b)`)

func validCommandOperand(s string) bool {
	if !utf8.ValidString(s) || strings.ContainsRune(s, utf8.RuneError) || secrets.Mask(s) != s ||
		strings.Contains(s, "{{secret:") || strings.Contains(s, "{{credential:") {
		return false
	}
	for _, r := range s {
		if r != '\n' && r != '\r' && r != '\t' && (!unicode.IsPrint(r) || unicode.In(r, unicode.Cf)) {
			return false
		}
	}
	return true
}

// Eligibility is independent of whether the full command fits in a chat
// preview. An empty preview with eligible=true permits an explicit code
// for the original immutable request, without exporting any of its text.
func inspectChannelCommand(p harness.PermissionRequest) (preview string, eligible bool) {
	if !channels.IsCommandTool(p.ToolName) || !p.TrustedBuiltin || p.ID == "" || p.MCPServer != "" || p.MCPTool != "" || p.ExternalACPParentID != "" ||
		p.CredentialScope != nil || p.CredentialTarget != "" || p.RequiresHuman || !utf8.Valid(p.Arguments) || harness.ExplicitSecretApproval(p) {
		return "", false
	}
	fields, ok := toolargs.Object(p.Arguments)
	if !ok {
		return "", false
	}
	show := len(p.Arguments) <= 4096
	validOperand := func(s string) bool {
		if !validCommandOperand(s) {
			return false
		}
		if show {
			// Exempt only the signer of a fully recognized bootstrap.
			hits := privateCommandText.FindAllString(s, 2)
			show = len(hits) == 0 || len(hits) == 1 && harness.IsProbeSignerThumbprint(s, hits[0])
		}
		return true
	}
	display := make(map[string]any, len(fields))
	for name, raw := range fields {
		switch {
		case p.ToolName == "execute" && (name == "script" || name == "executable"), p.ToolName == "bash" && (name == "command" || name == "description"):
			var s string
			if json.Unmarshal(raw, &s) != nil || strings.TrimSpace(s) == "" || !validOperand(s) {
				return "", false
			}
			display[name] = s
		case p.ToolName == "execute" && name == "args":
			var args []any
			if json.Unmarshal(raw, &args) != nil || args == nil {
				return "", false
			}
			for _, arg := range args {
				s, ok := arg.(string)
				if !ok || !validOperand(s) {
					return "", false
				}
			}
			display[name] = args
		case p.ToolName == "execute" && name == "timeout_seconds", p.ToolName == "bash" && name == "timeout":
			var seconds int64
			if string(raw) == "null" || json.Unmarshal(raw, &seconds) != nil || seconds < 0 {
				return "", false
			}
			display[name] = seconds
		default:
			return "", false
		}
	}
	if p.ToolName == "bash" && fields["command"] == nil || p.ToolName == "execute" && ((fields["script"] == nil) == (fields["executable"] == nil) || fields["script"] != nil && fields["args"] != nil) {
		return "", false
	}
	if !show {
		return "", true
	}
	// One JSON line keeps quotes, newlines and argv boundaries visible.
	body, err := json.Marshal(display)
	if err != nil {
		return "", false
	}
	if len(body) > 3200 {
		return "", true
	}
	sum := sha256.Sum256(p.Arguments)
	return "仅批准这一次调用。请核对命令、参数和目标，命令可能影响工作区外的文件。\n工具：" + channelToolDescription(p.ToolName) + "\n完整参数（JSON）\n" + string(body) + "\n参数指纹：" + hex.EncodeToString(sum[:6]), true
}

func channelCommandPreview(p harness.PermissionRequest) (string, bool) {
	preview, eligible := inspectChannelCommand(p)
	return preview, eligible && preview != ""
}

func (c *Client) commandReviewAllowed(d channels.Dispatch, x harness.Session, approval string) bool {
	return channelResumeAllowed(x, approval) && x.Mode != "plan" && !x.IsReadOnly() && !x.TeamControlled() && c.channels.CommandReviewEnabled(d, x)
}

// Never pass the preview to the model or combine it with model-authored prose.
func (c *Client) reviewChannelCommand(ctx context.Context, d channels.Dispatch, x harness.Session, state harness.ExecutionState, approval, id string, requests map[string]harness.PermissionRequest) (string, string, error) {
	if !c.commandReviewAllowed(d, x, approval) {
		return "当前会话不支持私聊命令审批，请在桌面检查。", "", nil
	}
	for _, item := range state.WaitingInputs {
		if !channels.IsCommandTool(item.ToolName) || commandReviewID(d, state, item) != id {
			continue
		}
		p := requests[item.ID]
		if c.channelResumeAutomatic(x, approval, p) {
			return "此命令可按当前权限恢复，请发送 /resume。", "", nil
		}
		preview, ok := channelCommandPreview(p)
		if !ok {
			return "无法完整、安全地展示这条命令，请在桌面检查。", "", nil
		}
		code, err := c.channels.Confirmation(ctx, d, state, item)
		if err != nil {
			return "", "", err
		}
		if code == "" {
			return "此调用已收到决定，请发送 /status 查看。", "", nil
		}
		return "会话：" + state.SessionID + "\n" + preview + "\n/approve " + code + "\n/deny " + code + "\n确认码自生成起 10 分钟内有效，过期请发送 /status。", code, nil
	}
	return "命令编号未匹配当前任务，请发送 /status 获取最新编号。", "", nil
}

// A checkpoint created under an earlier, more conservative classification
// can continue via /resume. Only skip collecting a code for an already
// automatic decision. The runtime re-evaluates the policy at actual resume.
func (c *Client) channelResumeAutomatic(x harness.Session, approval string, p harness.PermissionRequest) bool {
	if channelAutoApproves(x, approval, p) {
		return true
	}
	if !channelResumeAllowed(x, approval) || x.ApprovalMode != harness.ApprovalAuto || x.IsReadOnly() || x.Mode == "plan" || x.TeamControlled() ||
		!p.TrustedBuiltin || !channels.IsCommandTool(p.ToolName) || p.MCPServer != "" || p.MCPTool != "" || p.ExternalACPParentID != "" {
		return false
	}
	decision, ok := c.service.BackgroundConfiguredPermission(x, p)
	return ok && decision == harness.AllowOnce
}
