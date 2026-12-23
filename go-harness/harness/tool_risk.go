package harness

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	RiskLow  = "low"
	RiskHigh = "high"
)

// ToolRisk is shared by interactive sessions, their background children and
// managed team calls. The caller must enforce deny, tool ownership, and scope
// first. An allow rule can establish trust in an external tool but cannot
// override a known hazardous argument or the operator's Ask selection.
func ToolRisk(p PermissionRequest, cwd string, action PermissionAction) string {
	return toolRisk(p, cwd, action, false)
}

// TeamToolRisk is for calls whose role and coordinator binding were verified.
func TeamToolRisk(p PermissionRequest, cwd string, action PermissionAction) string {
	return toolRisk(p, cwd, action, true)
}

func toolRisk(p PermissionRequest, cwd string, action PermissionAction, managedTeam bool) string {
	if action == PermissionActionDeny || action == PermissionActionAsk || p.RequiresHuman ||
		p.CredentialScope != nil || p.CredentialTarget != "" || ExplicitApproval(p) {
		return RiskHigh
	}
	if sensitive, _ := IsSensitiveWorkspace(cwd); sensitive {
		return RiskHigh
	}
	command, paths, ok := permissionInputs(p)
	if !ok {
		return RiskHigh
	}
	cmd := command.text
	var accesses []DocumentAccess
	if _, file := documentTool(p.ToolName); file {
		accesses = p.DocumentAccesses()
	}
	for _, path := range paths {
		if len(accesses) == 1 && accesses[0].Path == path {
			if accesses[0].sensitive(cwd) {
				return RiskHigh
			}
		} else if sensitivePath(path, cwd) {
			return RiskHigh
		}
	}
	if !p.TrustedBuiltin {
		// The coordinator checks the actual task, recipient and role as well.
		if managedTeam && p.MCPServer == "agent-team" {
			switch p.MCPTool {
			case "read_team_result", "read_team_context", "submit_verdict":
				return RiskLow
			}
		}
		if action == PermissionActionAllow && (cmd == "" || !riskyCommand(cmd)) {
			return RiskLow
		}
		return RiskHigh
	}
	switch p.ToolName {
	case "bash", "execute", "powershell", "pwsh":
		if command.executable == "" {
			if probe, recognized := parseEgoProbe(cmd); recognized {
				if !probe.safeOutputs(cwd) {
					return RiskHigh
				}
				return RiskLow
			}
		}
		if command.executable != "" {
			if p.ToolName != "execute" || !command.ordinaryArgv() {
				return RiskHigh
			}
		} else if strings.TrimSpace(cmd) == "" || riskyCommand(cmd) && !installationProbe(cmd) {
			return RiskHigh
		}
		refs, uncertain := parseShellDocuments(cmd, 0)
		if uncertain {
			return RiskHigh
		}
		for _, ref := range refs {
			if ref.sensitive(cwd) {
				return RiskHigh
			}
		}
		return RiskLow
	case "write_file", "edit_file", "str_replace":
		if len(paths) == 0 {
			return RiskHigh
		}
		return RiskLow
	case "write_todos", "image_search", "task_note", "web_fetch", "host_opencli", "skill_manage":
		return RiskLow
	case "skill_edit":
		var edit struct {
			Action string `json:"action"`
		}
		if json.Unmarshal(p.Arguments, &edit) == nil && (edit.Action == "prepare" || edit.Action == "status") {
			return RiskLow
		}
		return RiskHigh
	case "secret_manage", "secret_read", "move_path", "delete_path", "schedule_manage", "set_search_provider":
		return RiskHigh
	case "skill_run":
		if action == PermissionActionAllow {
			return RiskLow
		}
		return RiskHigh
	}
	if !PermissionModeAuto.RequiresPermission(p.ToolName) {
		return RiskLow
	}
	return RiskHigh
}

var sensitiveResource = regexp.MustCompile(`(?i)(?:^|[\\/\s="'~:<>])(?:\.env(?:\.[\w.-]+)?|\.ssh|\.aws|\.gnupg|\.kube|\.npmrc|\.netrc|\.git[\\/](?:config|hooks)|id_(?:rsa|ed25519|ecdsa)|credentials(?:\.\w+)?|secrets?(?:\.\w+)?|shadow|passwd|sudoers|\.bashrc|\.zshrc|\.profile|\.bash_profile|(?:microsoft\.powershell_)?profile\.ps1)(?:$|[\\/\s"'|;])|\.(?:pem|pfx|key|p12)(?:$|[\s"'])`)

func sensitivePath(path, cwd string) bool {
	normalized := strings.ReplaceAll(path, "\\", "/")
	if sensitiveResource.MatchString(normalized) {
		return true
	}
	clean := filepath.Clean(normalized)
	if filepath.IsAbs(clean) {
		if cwd == "" {
			return true
		}
		rel, err := filepath.Rel(cwd, clean)
		if err != nil {
			return true
		}
		clean = rel
	}
	return !filepath.IsLocal(clean)
}

// The shell strategy is deliberately conservative about indirect evaluation,
// remote effects, destructive commands and credential access. This is a prompt
// policy, not a substitute for the execution backend's sandbox.
var (
	systemPath = regexp.MustCompile(`(?i)(?:^|[\s<>="'])(?:[a-z]:[\\/](?:windows|program files|programdata)|/(?:etc|usr|boot|root|var|dev|sys)/)`)
	// PowerShell's call operator commonly invokes a quoted executable under
	// Program Files. Its name and arguments still pass through all other rules.
	programInvocation = regexp.MustCompile(`(?i)&\s*(?:'[a-z]:[\\/]program files(?: \(x86\))?[\\/][^'\r\n]+\.exe'|"[a-z]:[\\/]program files(?: \(x86\))?[\\/][^"$\r\n]+\.exe")`)
)

var riskCommands = []*regexp.Regexp{
	regexp.MustCompile(`(?is)\bGet-Content\b.*&\s*\$|&\s*\(\s*Get-Content\b`),
	regexp.MustCompile(`(?i)\bnodejs(?:\.exe)?\s+(?:-[a-z]*[ep]\b|--(?:eval|print)\b)`),
	regexp.MustCompile(`(?i)(?:\$profile\b|\b(?:hklm|hkcu|registry):|\b(?:set|new|clear|rename)-itemproperty\b)`),
	regexp.MustCompile(`(?i)\bgit(?:\.exe)?\b[^\n;&|]*\b(?:(?:branch|tag)\s+[^\n;&|]*?(?:-d\b|--delete\b)|stash\s+(?:drop|clear)\b)`),
	regexp.MustCompile(`(?i)\b(?:rm|rmdir|unlink|del|erase|rd|remove-item|ri|clear-content|clear-item|format-volume|diskpart|mkfs|shred|truncate|takeown|icacls|chmod|chown|chgrp|set-acl|dd|sudo|runas|shutdown|reboot|restart-computer|stop-computer|kill|pkill|taskkill|stop-process|stop-service|restart-service|set-service|systemctl|schtasks|regedit|set-executionpolicy|set-mppreference|new-localuser|set-localuser|new-service|new-scheduledtask|register-scheduledtask|remove-[\w-]+|delete|wipefs|format|diskutil|bcdedit|uninstall-[\w-]+)\b`),
	regexp.MustCompile(`(?i)\bgit(?:\.exe)?\b[^\n;&|]*\b(?:push|reset|clean|restore|rebase|revert|commit|checkout|switch|merge|pull|config|update-ref|filter-branch|remote|credential)\b`),
	regexp.MustCompile(`(?i)\b(?:ssh|scp|sftp|rsync|plink|invoke-command|enter-pssession|new-pssession|send-mailmessage|send-message|publish-module|install-module|install-script|install-package|winget|choco|msiexec|reg|netsh|docker|kubectl|terraform|ansible-playbook)\b`),
	regexp.MustCompile(`(?i)\b(?:apt(?:-get)?|dnf|yum|pacman|brew|pip[3]?|uv|npm|pnpm|yarn|bun|cargo|go|dotnet|conda|gem)\b[^\n;&|]*\b(?:i|install|ci|uninstall|remove|add|publish|upgrade|update|get|deploy)\b`),
	regexp.MustCompile(`(?i)\b(?:curl|wget|iwr|irm|invoke-webrequest|invoke-restmethod)\b[^\n;&|]*(?:\s-(?:d|f|t|x|h|o|body|method|headers|infile|outfile)\b|--(?:data|upload|form|request|header)|\|)`),
	regexp.MustCompile(`(?i)(?:\b(?:eval|iex|invoke-expression|start-process|start-job|xargs|wscript|cscript|mshta|rundll32|certutil|base64|frombase64string)\b|(?:^|[\s;&|("'])source(?:\s|$)|(?:^|[\s;&|])(?:python[\d.]*|node|ruby|perl|php)(?:\.exe)?\s+(?:-[a-z]*[ce]\b|\S+\.(?:py|js|pl)\b)|\b(?:pwsh|powershell)(?:\.exe)?\s+[^|;&\n]*?-(?:file|e|ec|en|enc\w*)\b|\$\(|[\x60]|\$\{|\|\s*(?:pwsh|powershell|bash|sh)\b)`),
	regexp.MustCompile(`(?i)(?:\b(?:drop|truncate|alter)\s+(?:database|table|schema)\b|\bdelete\s+from\b|\b(?:password|token|api[_-]?key|authorization)\s*[:=]|\b(?:printenv|env)\s*(?:$|[|;])|(?:\$env:|\$|%)[\w-]*(?:secret|token|password|passwd|credential|api[_-]?key|private[_-]?key|access[_-]?key|auth)[\w-]*|\b(?:gci|dir|get-childitem|get-item)\s+env:|(?:^|[\s/\\<>="'])\.\.[\\/]|(?:^|[\s;&|])\S+\.(?:ps1|bat|cmd|sh)(?:\s|$))`),
}

func riskyCommand(cmd string) bool {
	if sensitiveResource.MatchString(cmd) || strings.ContainsRune(cmd, 0) {
		return true
	}
	if systemPath.MatchString(cmd) && systemPath.MatchString(programInvocation.ReplaceAllString(cmd, "")) {
		return true
	}
	for _, rule := range riskCommands {
		if rule.MatchString(cmd) {
			return true
		}
	}
	return false
}
