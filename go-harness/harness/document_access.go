package harness

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// DocumentAccess describes an explicit file operand. A document grant never
// grants a directory, an entire command line, or a different invocation.
type DocumentAccess struct {
	Path  string
	Write bool
}

func (a DocumentAccess) Outside(cwd string) bool {
	if a.Path == "/mnt/acp-workspace" || strings.HasPrefix(a.Path, "/mnt/acp-workspace/") {
		return false
	}
	if !filepath.IsAbs(a.Path) {
		// Check Windows separators and drive-relative names even on a
		// non-Windows coordinator reviewing another host's request.
		path := strings.ReplaceAll(a.Path, `\`, "/")
		return path != "" && (!filepath.IsLocal(path) || len(path) >= 2 && path[1] == ':')
	}
	rel, err := filepath.Rel(cwd, a.Path)
	return err != nil || !filepath.IsLocal(rel)
}

func (x Session) TeamDocumentAllowed(write bool) bool {
	b := x.Team
	if b == nil || b.BindingID == "" || b.ResourceIdentity == "" || b.ExecutionKind != "work" || b.ReviewOnly() || x.Mode == "plan" || x.IsReadOnly() || x.AutomationScope != "" {
		return false
	}
	if write {
		return slices.Contains(b.WriteDirectories, ".")
	}
	return b.ReadWorkspace
}

func documentTool(name string) (write, ok bool) {
	switch name {
	case "read_file":
		return false, true
	case "write_file", "edit_file", "str_replace":
		return true, true
	}
	return false, false
}

func shellTool(name string) bool {
	switch name {
	case "bash", "execute", "powershell", "pwsh":
		return true
	}
	return false
}

func (p PermissionRequest) DocumentAccesses() []DocumentAccess {
	if !p.TrustedBuiltin || p.MCPServer != "" || p.ExternalACPParentID != "" {
		return nil
	}
	if write, ok := documentTool(p.ToolName); ok {
		var args struct {
			Path string `json:"path"`
		}
		if json.Unmarshal(p.Arguments, &args) == nil && args.Path != "" {
			return []DocumentAccess{{args.Path, write}}
		}
	} else if shellTool(p.ToolName) {
		if cmd, _, ok := permissionArguments(p); ok && cmd != "" {
			refs, _ := shellDocuments(cmd)
			return refs
		}
	}
	return nil
}

// Recognize literal operands, quoted paths with spaces, pipelines, command
// separators and redirections in the two host shells. Unresolved file
// operands require review. This does not try to execute a shell parser.
var documentTokens = regexp.MustCompile(`"[^"\r\n]*"|'[^'\r\n]*'|>>?|<|[;|&\n]|[^\s;"'|&<>]+`)

func shellDocuments(cmd string) ([]DocumentAccess, bool) {
	// The validated bootstrap also understands WriteAllText and the exact
	// stderr merge before Out-File. Preserve both targets for file rules.
	if probe, ok := parseEgoProbe(cmd); ok {
		return probe.writes, false
	}
	return parseShellDocuments(cmd, 0)
}

// These parameters affect whether a positional operand is a file. PowerShell
// also accepts unambiguous prefixes, LiteralPath aliases and -Name:value.
func selectStringParameter(raw string) (name, attached string) {
	param, value, _ := strings.Cut(raw, ":")
	param = strings.ToLower(param)
	switch {
	case len(param) >= len("-patt") && strings.HasPrefix("-pattern", param):
		return "-pattern", value
	case param == "-path", param == "-lp", param == "-pspath",
		len(param) >= len("-lit") && strings.HasPrefix("-literalpath", param):
		return "-path", value
	}
	return raw, ""
}

func parseShellDocuments(cmd string, depth int) (refs []DocumentAccess, uncertain bool) {
	if depth > 2 {
		return nil, true
	}
	var op string
	var want, write, multiple, redirect, skipValue, nested, fileCommand, transfer bool
	var positionalPattern bool
	tokens := documentTokens.FindAllString(cmd, -1)
	for i, raw := range tokens {
		switch raw {
		case ";", "|", "\n", "&":
			if want || nested || skipValue || positionalPattern {
				uncertain = true
			}
			positionalPattern = false
			op = ""
			want, write, nested, fileCommand, transfer = false, false, false, false, false
			multiple = false
			redirect = false
			skipValue = false
			continue
		case ">", "<", ">>":
			uncertain = uncertain || skipValue || nested
			want = true
			write = raw != "<"
			redirect = true
			multiple = false
			skipValue = false
			continue
		}
		word := raw
		if len(word) >= 2 && (word[0] == '\'' || word[0] == '"') {
			word = word[1 : len(word)-1]
		}
		lower := strings.ToLower(word)
		if nested {
			nested = false
			if word == "" || word == raw && strings.ContainsAny(word, "$\x60%") {
				uncertain = true
				continue
			}
			if word != raw {
				inner, dynamic := parseShellDocuments(word, depth+1)
				refs = append(refs, inner...)
				uncertain = uncertain || dynamic
				continue
			}
			// PowerShell also accepts an unquoted command and its arguments.
			op = ""
		}
		if op == "" && !redirect {
			op = strings.TrimSuffix(lower[strings.LastIndexAny(lower, "/\\")+1:], ".exe")
			switch op {
			case "source", ".":
				// Sourcing executes the operand in the caller's shell.
				uncertain = true
			case "env":
				// A wrapper may change command lookup or inject another
				// program. Still collect visible operands of a direct child.
				uncertain = true
				op = ""
			case "select-string", "sls":
				// Pipeline input needs no file. PowerShell binds named
				// parameters first, even when -Pattern follows a path.
				op, multiple, write = "select-string", true, false
				positionalPattern = true
				for _, arg := range tokens[i+1:] {
					if arg == ";" || arg == "|" || arg == "\n" || arg == "&" {
						break
					}
					if param, _ := selectStringParameter(arg); param == "-pattern" {
						positionalPattern = false
						break
					}
				}
			case "get-content", "gc", "type", "cat", "head", "tail", "more", "less", "wc", "import-csv", "import-clixml", "get-filehash":
				want = true
				write = false
				multiple = true
			case "set-content", "sc", "add-content", "ac", "out-file", "tee", "tee-object", "export-csv", "export-clixml", "touch":
				want = true
				write = true
				multiple = op == "tee" || op == "touch"
			case "cp", "copy", "copy-item", "mv", "move", "move-item":
				transfer = true
				want = true
				write = false
				multiple = true
			}
			fileCommand = want || op == "select-string"
			continue
		}
		if skipValue {
			if raw == word && strings.HasPrefix(word, "-") {
				uncertain = true
			}
			skipValue = false
			continue
		}
		if op == "select-string" && !redirect && raw == word && strings.HasPrefix(word, "-") {
			param, attached := selectStringParameter(word)
			switch param {
			case "-pattern":
				skipValue = attached == ""
				continue
			case "-path":
				want = true
				if attached == "" {
					continue
				}
				word = attached
			}
		}
		if strings.HasPrefix(word, "-") && !redirect && (op != "select-string" || raw == word) {
			switch op {
			case "bash", "sh", "zsh":
				nested = lower == "-c" || lower == "-lc"
				if !nested && lower != "--noprofile" && lower != "--norc" {
					uncertain = true
				}
			case "pwsh", "powershell":
				nested = lower == "-command" || lower == "-c"
				if !nested && lower != "-noprofile" && lower != "-noninteractive" && lower != "-nologo" {
					uncertain = true
				}
			}
			if !fileCommand {
				continue
			}
			// Accept only options whose arity and direction are known.
			// PowerShell abbreviations/inline values and cp -t can put the
			// actual target somewhere other than the next positional word.
			switch lower {
			case "-path", "-literalpath", "-filepath", "-outfile", "-destination":
				want = true
				if lower == "-destination" || lower == "-outfile" {
					write = true
				} else if transfer {
					write = false
				}
			case "-value", "-encoding", "-itemtype", "-pattern", "-filter", "-delimiter", "-totalcount", "-tail", "-readcount", "-erroraction":
				skipValue = true
			case "-raw", "-force", "-append", "-nonewline", "-notypeinformation", "-simplematch", "-quiet":
				// Named switches do not consume an operand.
			default:
				switch {
				case op == "select-string" && (lower == "-inputobject" || lower == "-context" || lower == "-culture"):
					skipValue = true
				case op == "select-string" && (lower == "-allmatches" || lower == "-casesensitive" || lower == "-notmatch" || lower == "-list" || lower == "-noemphasis"):
					// Switches do not consume the next operand.
				case (op == "head" || op == "tail") && (word == "-n" || word == "-c"):
					skipValue = true
				case op == "wc" && (word == "-l" || word == "-w" || word == "-c"),
					op == "cat" && word == "-n", op == "tee" && (word == "-a" || word == "--append"):
					// Supported switches without an argument.
				default:
					uncertain = true
				}
			}
			continue
		}
		if !want && !multiple {
			continue
		}
		if positionalPattern && !want {
			positionalPattern = false
			continue
		}
		if word == "" || strings.ContainsAny(word, "$\x60*?%") || strings.HasPrefix(word, "~") {
			uncertain = true
		} else if word != "-" && !strings.HasPrefix(word, "&") {
			refs = append(refs, DocumentAccess{word, write})
		}
		if transfer {
			write = true
		}
		want = false
		redirect = false
	}
	return refs, uncertain || want || nested || skipValue || positionalPattern
}

// Approved text files may live outside the primary root. Sensitive locations,
// executable output and host configuration retain a separate confirmation.
var sensitiveDocument = regexp.MustCompile(`(?i)(?:^|/)(?:\.git|\.config|\.azure|\.docker|\.codex|\.deerflow|\.local/share/keyrings|AppData/(?:Roaming/Microsoft/Credentials|Local/Microsoft/Credentials|Roaming/Microsoft/Windows/Start Menu/Programs/Startup)|Library/Keychains|user-data/(?:config|runtime)|\.git-credentials|\.pypirc|\.bash_history|\.zsh_history|\.npmrc|\.envrc|\.profile|\.ssh|\.kube|\.gnupg)(?:/|$)|\.(?:kdbx|jks|keystore|p8|ppk)$`)
var executableDocument = regexp.MustCompile(`(?i)\.(?:exe|dll|com|msi|ps1|psm1|psd1|cmd|bat|vbs|js|mjs|sh|bash|zsh|py|reg|lnk|desktop|service|dylib|so)$`)

func (a DocumentAccess) sensitive(cwd string) bool {
	normalized := strings.ReplaceAll(a.Path, `\`, "/")
	if sensitiveResource.MatchString(normalized) {
		return true
	}
	if !a.Outside(cwd) {
		return sensitivePath(a.Path, cwd)
	}
	// External document policy only covers fully qualified paths. Neither
	// traversal nor drive-relative or root-relative names are eligible.
	if !filepath.IsAbs(a.Path) {
		return true
	}
	clean := filepath.ToSlash(filepath.Clean(a.Path))
	return cwd == "" || systemPath.MatchString(clean) || sensitiveDocument.MatchString(clean) ||
		a.Write && executableDocument.MatchString(clean) || strings.HasPrefix(clean, "//") || strings.HasPrefix(clean, "/proc/")
}
