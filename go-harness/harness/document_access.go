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

type shellDocRef struct {
	path  string
	dir   string
	write bool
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
	return p.documentAccesses(false, "")
}

// DocumentAccessesIn resolves relative parent-traversal operands against
// tracked literal working directories when each directory component is verified
// as a real non-symlink directory under cwd.
func (p PermissionRequest) DocumentAccessesIn(cwd string) []DocumentAccess {
	return p.documentAccesses(false, cwd)
}

func (p PermissionRequest) documentAccesses(includeAliases bool, cwd string) []DocumentAccess {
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
			refs, _ := shellDocumentAccesses(cmd, includeAliases, cwd)
			return refs
		}
	}
	return nil
}

func shellDocuments(cmd string) ([]DocumentAccess, bool) {
	return shellDocumentAccesses(cmd, false, "")
}

func shellDocumentAccesses(cmd string, includeAliases bool, cwd string) ([]DocumentAccess, bool) {
	// The validated bootstrap also understands WriteAllText and the exact
	// stderr merge before Out-File. Preserve both targets for file rules.
	if probe, ok := parseEgoProbe(cmd); ok {
		return probe.writes, false
	}
	rawRefs, uncertain := parseShellDocRefs(ShellReviewText(cmd), 0)
	return materializeDocRefs(rawRefs, includeAliases, cwd), uncertain
}

func parseShellDocuments(cmd string, depth int, includeAliases bool) ([]DocumentAccess, bool) {
	rawRefs, uncertain := parseShellDocRefs(cmd, depth)
	return materializeDocRefs(rawRefs, includeAliases, ""), uncertain
}

func materializeDocRefs(rawRefs []shellDocRef, includeAliases bool, cwd string) []DocumentAccess {
	if len(rawRefs) == 0 {
		return nil
	}
	refs := make([]DocumentAccess, 0, len(rawRefs))
	for _, r := range rawRefs {
		slash := strings.ReplaceAll(r.path, `\`, "/")
		hasParent := !filepath.IsAbs(r.path) && !filepath.IsLocal(slash)
		if hasParent && r.dir != "" {
			resolved := filepath.ToSlash(filepath.Clean(filepath.Join(r.dir, slash)))
			if filepath.IsLocal(resolved) && resolved != "." {
				if includeAliases {
					refs = append(refs, DocumentAccess{r.path, r.write})
					refs = append(refs, DocumentAccess{resolved, r.write})
					continue
				}
				if cwd != "" && RealDirUnder(cwd, r.dir) {
					refs = append(refs, DocumentAccess{resolved, r.write})
					continue
				}
			}
		}
		refs = append(refs, DocumentAccess{r.path, r.write})
		// A failed directory change may leave the shell in the old
		// directory. Match restrictions against both spellings.
		if includeAliases && r.dir != "" && filepath.IsLocal(slash) {
			refs = append(refs, DocumentAccess{filepath.Join(r.dir, r.path), r.write})
		}
	}
	return refs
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

func stripTokenQuotes(s string) string {
	if len(s) >= 2 && (s[0] == '\'' || s[0] == '"') && s[len(s)-1] == s[0] {
		return s[1 : len(s)-1]
	}
	return s
}

func parseShellDocRefs(cmd string, depth int) (refs []shellDocRef, uncertain bool) {
	if depth > 2 {
		return nil, true
	}
	prog := ParseShell(cmd)
	if prog.Uncertain {
		uncertain = true
	}
	var dir string
	var dirStack []string

	for _, pipe := range prog.Pipelines {
		if pipe.AfterUncertainBoundary {
			uncertain = true
		}
		for _, stage := range pipe.Stages {
			if stage.Uncertain {
				uncertain = true
			}
			stageRefs, stageUnc := inspectDocStage(stage, depth, &dir, &dirStack)
			refs = append(refs, stageRefs...)
			if stageUnc {
				uncertain = true
			}
		}
	}
	return refs, uncertain
}

func inspectDocStage(stage ShellCommand, depth int, dir *string, dirStack *[]string) (refs []shellDocRef, uncertain bool) {
	// Always collect explicit file redirections on this stage.
	appendRedirects := func() {
		for _, r := range stage.Redirects {
			if r.Target == nil {
				uncertain = true
				continue
			}
			word := r.Target.Value
			if word == "" || strings.ContainsAny(word, "$\x60*?%") || strings.HasPrefix(word, "~") {
				uncertain = true
			} else if word != "-" && !strings.HasPrefix(word, "&") {
				refs = append(refs, shellDocRef{path: word, dir: *dir, write: r.Write})
			}
		}
	}

	if stage.NameToken == nil {
		appendRedirects()
		return refs, uncertain
	}

	op := stage.Name
	args := stage.Args

	// Handle `env [VAR=VAL ...] child args...`: mark uncertain and still
	// collect visible operands of the direct child command.
	if op == "env" {
		uncertain = true
		idx := 0
		for idx < len(args) {
			a := args[idx]
			if a.Kind == ShellTokWord && a.Quote == 0 && strings.Contains(a.Raw, "=") && !strings.HasPrefix(a.Raw, "-") {
				idx++
				continue
			}
			break
		}
		if idx < len(args) && args[idx].Kind == ShellTokWord {
			child := stage
			tok := args[idx]
			child.NameToken = &tok
			child.RawName = tok.Raw
			child.Name = normalizeCommandName(tok.Value)
			child.Args = args[idx+1:]
			childRefs, childUnc := inspectDocStage(child, depth, dir, dirStack)
			refs = append(refs, childRefs...)
			uncertain = uncertain || childUnc
			return refs, uncertain
		}
		appendRedirects()
		return refs, uncertain
	}

	switch op {
	case "source", ".":
		// Sourcing executes the operand in the caller's shell.
		uncertain = true
		appendRedirects()
		return refs, uncertain
	case "set-location", "cd", "chdir", "sl", "push-location", "pushd", "pop-location", "popd":
		kind, target, _, ok := ParseDirCommand(stage)
		if !ok {
			uncertain = true
			appendRedirects()
			return refs, uncertain
		}
		switch kind {
		case "pop":
			if len(*dirStack) == 0 {
				uncertain = true
				break
			}
			*dir = (*dirStack)[len(*dirStack)-1]
			*dirStack = (*dirStack)[:len(*dirStack)-1]
		case "cd", "push":
			nextDir := filepath.ToSlash(filepath.Clean(filepath.Join(*dir, target)))
			if !filepath.IsLocal(nextDir) {
				uncertain = true
				break
			}
			if nextDir == "." {
				nextDir = ""
			}
			if kind == "push" {
				*dirStack = append(*dirStack, *dir)
			}
			*dir = nextDir
		}
		appendRedirects()
		return refs, uncertain
	}

	var want, write, multiple, skipValue, nested, fileCommand, transfer, positionalPattern bool
	switch op {
	case "node":
		// Node options are case sensitive. A direct syntax check
		// reads its operand even though it does not run the script.
		want = len(args) > 0 && args[0].Raw == "--check"
		// The independent reviewer validates that the directory
		// actually exists and is still inside the workspace.
		uncertain = uncertain || want && *dir != ""
	case "select-string", "sls":
		// Pipeline input needs no file. PowerShell binds named
		// parameters first, even when -Pattern follows a path.
		op, multiple, write = "select-string", true, false
		positionalPattern = true
		for _, a := range args {
			if a.Kind == ShellTokWord && a.Quote == 0 && strings.HasPrefix(a.Raw, "-") {
				if param, _ := selectStringParameter(a.Raw); param == "-pattern" {
					positionalPattern = false
					break
				}
			}
		}
	case "get-content", "gc", "type", "cat", "head", "tail", "more", "less", "wc", "import-csv", "import-clixml", "get-filehash", "format-hex":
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

	for i := 0; i < len(args); i++ {
		tok := args[i]
		if tok.Kind != ShellTokWord {
			if tok.Kind == ShellTokBlock && !fileCommand && !nested && !skipValue {
				continue
			}
			if fileCommand || nested || skipValue {
				uncertain = true
			}
			continue
		}
		raw := tok.Raw
		word := tok.Value
		lower := strings.ToLower(word)

		if nested {
			nested = false
			if word == "" || tok.Quote == 0 && strings.ContainsAny(word, "$\x60%") {
				uncertain = true
				continue
			}
			if tok.Quote != 0 {
				inner, dynamic := parseShellDocRefs(word, depth+1)
				refs = append(refs, inner...)
				uncertain = uncertain || dynamic
				continue
			}
			// PowerShell also accepts an unquoted command and its arguments.
			child := stage
			child.NameToken = &tok
			child.RawName = tok.Raw
			child.Name = normalizeCommandName(tok.Value)
			child.Args = args[i+1:]
			childRefs, childUnc := inspectDocStage(child, depth, dir, dirStack)
			refs = append(refs, childRefs...)
			uncertain = uncertain || childUnc
			return refs, uncertain
		}

		if skipValue {
			if tok.Quote == 0 && strings.HasPrefix(word, "-") {
				uncertain = true
			}
			skipValue = false
			continue
		}

		if op == "select-string" && tok.Quote == 0 && strings.HasPrefix(raw, "-") {
			param, attached := selectStringParameter(raw)
			switch param {
			case "-pattern":
				skipValue = attached == ""
				continue
			case "-path":
				want = true
				if attached == "" {
					continue
				}
				word = stripTokenQuotes(attached)
				raw = "" // treat as operand below
			}
		}

		if strings.HasPrefix(word, "-") && (op != "select-string" || tok.Quote == 0 && raw != "") {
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
				case op == "node" && raw == "--check":
					// The next operand is the script path.
				case (op == "get-content" || op == "gc" || op == "type" || op == "cat") && (lower == "-first" || lower == "-head"):
					skipValue = true
				case op == "select-string" && (lower == "-inputobject" || lower == "-context" || lower == "-culture"):
					skipValue = true
				case op == "select-string" && (lower == "-allmatches" || lower == "-casesensitive" || lower == "-notmatch" || lower == "-list" || lower == "-noemphasis"):
					// Switches do not consume the next operand.
				case op == "format-hex" && (lower == "-count" || lower == "-offset"):
					skipValue = true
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
			refs = append(refs, shellDocRef{path: word, dir: *dir, write: write})
		}
		if transfer {
			write = true
		}
		want = false
	}

	appendRedirects()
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
