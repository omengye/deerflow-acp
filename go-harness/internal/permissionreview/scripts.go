package permissionreview

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

// Review the original arguments even for file operands. Only literal, bounded
// commands can dispense with an executable script's source and version check.
const literalPath = `(?:"[^"\r\n]+"|'[^'\r\n]+'|[^\s"';|&]+)`
const fileOption = `(?:-(?:raw|force|path|literalpath|filepath|value|append|nonewline)|-(?:encoding|erroraction|ea)\s+[a-z0-9-]+|-(?:tail|totalcount|head|first|readcount)\s+\d+)`
const fileArg = `(?:` + fileOption + `\s+)*` + literalPath + `(?:\s+` + fileOption + `)*`
const textArg = `(?:\$[a-z_]\w*|'[^'\r\n]*'|"[^"$\r\n]*")`
const coreModule = `(?:node:)?(?:assert(?:/strict)?|buffer|crypto|events|fs(?:/promises)?|http|https|os|path(?:/posix|/win32)?|perf_hooks|querystring|readline(?:/promises)?|stream(?:/promises|/web|/consumers)?|string_decoder|timers(?:/promises)?|url|util(?:/types)?|zlib)`

var (
	changeDir   = regexp.MustCompile(`(?i)(?:^|[\s;&|({])(?:cd|chdir|sl|set-location|pushd|popd|push-location|pop-location)(?:\s|$)`)
	scriptRef   = regexp.MustCompile(`(?i)(?:"[^"\r\n]+` + scriptExt + `"|'[^'\r\n]+` + scriptExt + `'|(?:^|[\s(,])[^\s"'(),]+` + scriptExt + `)`)
	replaceRead = regexp.MustCompile(`(?i)^\(\s*get-content\s+` + fileArg + `\s*\)\.replace\(\s*` + textArg + `\s*,\s*` + textArg + `\s*\)$`)
	nodeRead    = regexp.MustCompile(`^node(?:\.exe)?\s+(?:-p|--print)\s+"require\('(?:node:)?fs'\)\.readFileSync\('[a-zA-Z0-9_./ -]+` + scriptExt + `',\s*'utf-?8'\)\.split\('[^'"$\r\n]*'\)\.length"$`)
	dynamic     = regexp.MustCompile(`(?i)\b(?:import|require)\s*\(`)
	dynamicExec = regexp.MustCompile(`(?i)\b(?:node(?:js)?|python[\d.]*|cmd|pwsh|powershell|bash|sh)(?:\.exe)?['"]?\s+(?:(?:/c|-file|-command|--check|--eval|--print|-[cep])\s+)?["']?\$`)
	// Core module names identify runtime APIs, not files. The reviewer still
	// sees the entire source and must judge how those APIs are used.
	nodeCommand           = regexp.MustCompile(`(?i)\bnode(?:js)?(?:\.exe)?['"]?\s+(?:-[a-z]*[ep]|--eval|--print)\s+`)
	nodeBuiltin           = regexp.MustCompile(`\b(?:import|require)\s*\(\s*(?:'` + coreModule + `'|"` + coreModule + `")\s*\)`)
	staticJSONRequire     = regexp.MustCompile(`\brequire\s*\(\s*(?:'([a-zA-Z0-9_./\\-]+\.json)'|"([a-zA-Z0-9_./\\-]+\.json)")\s*\)`)
	barePackageRequire    = regexp.MustCompile(`\b(?:import|require)\s*\(\s*(?:'((?:@[a-z0-9][a-z0-9._-]*/)?[a-z0-9][a-z0-9._-]*(?:/[a-z0-9][a-z0-9._-]*)*)'|"((?:@[a-z0-9][a-z0-9._-]*/)?[a-z0-9][a-z0-9._-]*(?:/[a-z0-9][a-z0-9._-]*)*)")\s*\)`)
	pythonFromImport      = regexp.MustCompile(`(?i)\bfrom\s+[a-zA-Z0-9_.]+\s+import\s*\(`)
	pythonDynamicImport   = regexp.MustCompile(`(?i)\b__import__\s*\(|\bimportlib\.import_module\s*\(`)
	endsWithScriptExtRe   = regexp.MustCompile(`(?i)` + scriptExt + `$`)
	fileImport            = regexp.MustCompile(`(?i)\b(?:import|require)\s*\(\s*(?:"[^"\r\n]+` + scriptExt + `"|'[^'\r\n]+` + scriptExt + `')\s*\)`)
	herePipe              = regexp.MustCompile(`(?m)^['"]@[ \t]*\|`)
	editLiteral           = regexp.MustCompile(`(?is)(?:\.replace\(\s*` + textArg + `\s*,\s*|\.substring\([^;\r\n]*\)\s*\+\s*)(@'\r?\n.*?\n'@)`)
	readPathSubexprPrefix = regexp.MustCompile(`(?i)\(\s*(?:resolve-path|test-path|get-item|get-filehash|split-path)(?:\s+-(?:literal)?path)?$`)
)

var knownWindowsCmdShims = map[string]bool{
	"npm.cmd":      true,
	"npx.cmd":      true,
	"pnpm.cmd":     true,
	"pnpx.cmd":     true,
	"yarn.cmd":     true,
	"corepack.cmd": true,
}

var forbiddenNodeModules = map[string]bool{
	"child_process":  true,
	"vm":             true,
	"worker_threads": true,
	"module":         true,
	"inspector":      true,
	"cluster":        true,
	"v8":             true,
	"dgram":          true,
	"net":            true,
	"tls":            true,
	"repl":           true,
	"process":        true,
}

func hasPythonDynamicImport(script string) bool {
	if pythonDynamicImport.MatchString(script) {
		return true
	}
	return dynamic.MatchString(pythonFromImport.ReplaceAllString(script, ""))
}

func isNestedShellStage(st harness.ShellCommand) bool {
	if st.Uncertain {
		return true
	}
	switch st.Name {
	case "bash", "sh", "zsh", "pwsh", "powershell", "cmd", "iex", "invoke-expression", "eval", "source", ".":
		return true
	}
	return false
}

func isInterpreterStageName(name string) bool {
	switch name {
	case "node", "nodejs", "ruby", "perl", "php":
		return true
	}
	return pythonExeName.MatchString(name)
}

func isInlineCodeExecStage(st harness.ShellCommand) bool {
	if isNestedShellStage(st) {
		return true
	}
	switch st.Name {
	case "start-process", "wscript", "cscript", "mshta", "rundll32":
		return true
	}
	hasInterpreter := isInterpreterStageName(st.Name)
	if !hasInterpreter && len(st.Args) > 0 && st.Args[0].Kind == harness.ShellTokWord {
		sub := strings.ToLower(st.Args[0].Value)
		if idx := strings.LastIndexAny(sub, `/\`); idx >= 0 {
			sub = sub[idx+1:]
		}
		sub = strings.TrimSuffix(sub, ".exe")
		hasInterpreter = isInterpreterStageName(sub)
	}
	if hasInterpreter {
		for _, a := range st.Args {
			if a.Kind != harness.ShellTokWord {
				continue
			}
			if a.Quote == 0 && strings.HasPrefix(a.Raw, "-") {
				lower := strings.ToLower(a.Raw)
				if lower == "--eval" || lower == "--print" || lower == "-c" || lower == "-e" || lower == "-p" {
					return true
				}
				if !strings.HasPrefix(lower, "--") && strings.ContainsAny(lower[1:], "cep") {
					return true
				}
			}
		}
	}
	return false
}

func pipelineHasRiskyDirChange(pipe harness.ShellPipeline) bool {
	for _, st := range pipe.Stages {
		nested := isNestedShellStage(st)
		for _, tok := range st.Tokens {
			switch tok.Kind {
			case harness.ShellTokBlock:
				if changeDir.MatchString(tok.Raw) {
					return true
				}
			case harness.ShellTokWord:
				switch tok.Quote {
				case 0:
					if changeDir.MatchString(tok.Raw) {
						return true
					}
				case '"':
					if (strings.ContainsAny(tok.Value, "$\x60") || nested) && changeDir.MatchString(tok.Value) {
						return true
					}
				case '\'':
					if nested && changeDir.MatchString(tok.Value) {
						return true
					}
				}
			}
		}
	}
	return false
}

// maskQuotedDataArgs replaces the interior of non-path quoted string arguments
// to non-inline-code commands with equal-length spaces so script-extension and
// ref scans preserve exact byte offsets while ignoring remote command strings
// or descriptive data literals (e.g. `python up.py 'tail -15 static/sw.js'`).
func maskQuotedDataArgs(pipe harness.ShellPipeline) string {
	buf := []byte(pipe.Raw)
	masked := false
	for _, st := range pipe.Stages {
		if st.Uncertain || st.NameToken == nil || isInlineCodeExecStage(st) {
			continue
		}
		for _, tok := range st.Args {
			if tok.Kind != harness.ShellTokWord {
				continue
			}
			if tok.Quote != '\'' && !(tok.Quote == '"' && !strings.ContainsAny(tok.Value, "$\x60")) {
				continue
			}
			trimmed := strings.TrimSpace(tok.Value)
			if strings.Contains(strings.ToLower(trimmed), "file:") || dynamic.MatchString(trimmed) {
				continue
			}
			if !strings.ContainsAny(trimmed, ";|\r\n") && hasExecutableScriptExt(trimmed) && endsWithScriptExtRe.MatchString(trimmed) {
				continue
			}
			relStart := tok.Start - pipe.Start
			relEnd := tok.End - pipe.Start
			if relStart >= 0 && relEnd <= len(buf) && relEnd-relStart >= 2 {
				for i := relStart + 1; i < relEnd-1; i++ {
					buf[i] = ' '
				}
				masked = true
			}
		}
	}
	if !masked {
		return pipe.Raw
	}
	return string(buf)
}

func isKnownWindowsCmdShim(root, dir string, pipe harness.ShellPipeline, ref []int) bool {
	name := cleanScriptRefName(pipe.Raw[ref[0]:ref[1]])
	if name == "" || strings.ContainsAny(name, `/\:`) || !knownWindowsCmdShims[strings.ToLower(name)] {
		return false
	}
	trimStart := ref[0]
	for trimStart < ref[1] && strings.ContainsRune(" \t\r\n(,", rune(pipe.Raw[trimStart])) {
		trimStart++
	}
	absStart := pipe.Start + trimStart
	absEnd := pipe.Start + ref[1]
	inCmdPos := false
	for _, st := range pipe.Stages {
		if !st.Uncertain && st.NameToken != nil && st.NameToken.Start == absStart && st.NameToken.End == absEnd {
			inCmdPos = true
			break
		}
	}
	if !inCmdPos {
		return false
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return false
	}
	defer r.Close()
	if _, err := r.Lstat(name); !os.IsNotExist(err) {
		return false
	}
	if dir != "" {
		if _, err := r.Lstat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			return false
		}
	}
	return true
}

func stripSafeNodeRequires(root, rel, script string, allowBarePackages bool) string {
	cleaned := nodeBuiltin.ReplaceAllString(script, "")
	scriptDir := filepath.Dir(rel)
	if scriptDir == "." {
		scriptDir = ""
	}
	cleaned = staticJSONRequire.ReplaceAllStringFunc(cleaned, func(match string) string {
		sub := staticJSONRequire.FindStringSubmatch(match)
		if len(sub) < 3 {
			return match
		}
		target := sub[1]
		if target == "" {
			target = sub[2]
		}
		jsonRel, ok := scriptPath(root, scriptDir, target, true)
		if !ok || sensitive.MatchString(jsonRel) || secretAccess.MatchString(jsonRel) {
			return match
		}
		return ""
	})
	if allowBarePackages {
		cleaned = barePackageRequire.ReplaceAllStringFunc(cleaned, func(match string) string {
			sub := barePackageRequire.FindStringSubmatch(match)
			if len(sub) < 3 {
				return match
			}
			spec := sub[1]
			if spec == "" {
				spec = sub[2]
			}
			if hasExecutableScriptExt(spec) {
				return match
			}
			top := strings.ToLower(strings.TrimPrefix(spec, "node:"))
			if slash := strings.IndexByte(top, '/'); slash >= 0 {
				top = top[:slash]
			}
			if forbiddenNodeModules[top] {
				return match
			}
			return ""
		})
	}
	return cleaned
}

func hasRustcSourceRef(cmd string) bool {
	lower := strings.ToLower(cmd)
	return strings.Contains(lower, "rustc") && strings.Contains(lower, ".rs")
}

var comparisonOperators = []string{
	"-notcontains", "-notmatch", "-inotmatch", "-cnotmatch",
	"-notlike", "-inotlike", "-cnotlike",
	"-contains", "-imatch", "-cmatch", "-match",
	"-ilike", "-clike", "-like",
	"-ieq", "-ceq", "-eq", "-ine", "-cne", "-ne",
}

var stringMethodPrefixes = []string{
	".contains(", ".endswith(", ".startswith(", ".indexof(",
}

func isExecCommandWord(word string) bool {
	name := strings.ToLower(word)
	if idx := strings.LastIndexAny(name, `/\`); idx >= 0 {
		name = name[idx+1:]
	}
	name = strings.TrimSuffix(name, ".exe")
	switch name {
	case "node", "nodejs", "python", "python3", "pwsh", "powershell", "cmd", "bash", "sh",
		"source", ".", "start-process", "iex", "invoke-expression", "wscript", "cscript":
		return true
	}
	return false
}

func endsWithComparisonOp(before string) bool {
	lower := strings.ToLower(before)
	for _, m := range stringMethodPrefixes {
		if strings.HasSuffix(lower, m) {
			return true
		}
	}
	for _, op := range comparisonOperators {
		if strings.HasSuffix(lower, op) {
			idx := len(lower) - len(op)
			if idx == 0 {
				return true
			}
			prev := lower[idx-1]
			if prev == ' ' || prev == '\t' || prev == '(' || prev == '{' {
				return true
			}
		}
	}
	return false
}

func isNonExecutingScriptRef(pipe harness.ShellPipeline, ref []int, root, dir string) (skip, valid bool) {
	rawTok := pipe.Raw[ref[0]:ref[1]]
	trimmed := strings.TrimSpace(rawTok)
	before := strings.TrimRight(pipe.Raw[:ref[0]], " \t")

	// Case A: Quoted string literal operand to a PowerShell comparison operator
	// or string method (e.g. `$_.CommandLine -match 'app.cjs'`).
	if len(trimmed) >= 2 && (trimmed[0] == '\'' || trimmed[0] == '"') && trimmed[len(trimmed)-1] == trimmed[0] &&
		(trimmed[0] == '\'' || !strings.ContainsAny(trimmed, "$\x60")) {
		if endsWithComparisonOp(before) {
			return true, true
		}
	}

	// Case B: Read-only path/metadata subexpression inside a non-executing
	// expression, e.g. `$n.CommandLine.Contains((Resolve-Path wechat-local/app.cjs).Path)`.
	m := readPathSubexprPrefix.FindStringIndex(before)
	if m == nil {
		return false, false
	}
	after := strings.TrimLeft(pipe.Raw[ref[1]:], " \t")
	if !strings.HasPrefix(after, ")") {
		return false, false
	}
	outerBefore := strings.TrimRight(before[:m[0]], " \t")
	if outerBefore == "" {
		return false, false
	}
	last := outerBefore[len(outerBefore)-1]
	if last == '&' || last == '.' || last == '|' || last == ';' || last == '\n' {
		return false, false
	}
	// Reject if preceded by an interpreter/launcher word (e.g. `node (Resolve-Path app.cjs)`).
	wordStart := len(outerBefore)
	for wordStart > 0 && !strings.ContainsRune(" \t\r\n;|&({", rune(outerBefore[wordStart-1])) {
		wordStart--
	}
	if isExecCommandWord(strings.Trim(outerBefore[wordStart:], "'\"")) {
		return false, false
	}
	for _, st := range pipe.Stages {
		if st.CallOp || isExecCommandWord(st.Name) {
			return false, false
		}
	}
	name := cleanScriptRefName(rawTok)
	if strings.HasPrefix(strings.ToLower(name), "file:") {
		return true, false
	}
	rel, ok := scriptPath(root, dir, name, true)
	if !ok || !literalTarget(root, rel, false) {
		return true, false
	}
	return true, true
}

func rustcFlagTakesValue(flag string) bool {
	switch strings.ToLower(flag) {
	case "-o", "--edition", "-c", "-l", "-a", "-w", "-d", "-f",
		"--out-dir", "--crate-name", "--crate-type", "--target", "--cfg",
		"--emit", "--extern", "--cap-lints", "--color", "--error-format",
		"--sysroot", "--remap-path-prefix":
		return true
	}
	return false
}

func attachRustcSources(root, dir string, pipe harness.ShellPipeline, scripts map[string]string, opts OperationOptions) bool {
	for _, st := range pipe.Stages {
		if st.Uncertain || st.Name != "rustc" {
			continue
		}
		skipNext := false
		for _, arg := range st.Args {
			if arg.Kind != harness.ShellTokWord {
				continue
			}
			if skipNext {
				skipNext = false
				continue
			}
			if arg.Quote == 0 && strings.HasPrefix(arg.Raw, "-") {
				if rustcFlagTakesValue(arg.Raw) {
					skipNext = true
				}
				continue
			}
			val := arg.Value
			if !strings.HasSuffix(strings.ToLower(val), ".rs") || strings.HasPrefix(val, "-") {
				continue
			}
			rel, ok := scriptPath(root, dir, val, true)
			if !ok || !literalTarget(root, rel, false) {
				return false
			}
			if sensitive.MatchString(rel) || secretAccess.MatchString(rel) {
				return false
			}
			if _, seen := scripts[rel]; seen {
				continue
			}
			if len(scripts) >= 4 || opts.AllowRead != nil && !opts.AllowRead(rel) {
				return false
			}
			src, ok := ReadWorkspaceScript(root, rel)
			if !ok {
				return false
			}
			if sensitive.MatchString(src) || secretAccess.MatchString(src) {
				return false
			}
			scripts[rel] = src
		}
	}
	return true
}

func attachNestedPowerShellEvidence(root, scriptRel, scriptBody string, writes map[string]string, opts OperationOptions, scripts map[string]string) bool {
	if !opts.AllowWorkspaceScripts || !strings.EqualFold(filepath.Ext(scriptRel), ".ps1") {
		return true
	}
	baseDir := filepath.Dir(scriptRel)
	if baseDir == "." {
		baseDir = ""
	}
	innerDir := baseDir
	var innerStack []string
	innerProg := harness.ParseShell(scriptBody)
	for _, innerPipe := range innerProg.Pipelines {
		if len(innerPipe.Stages) == 1 && isDirStageName(innerPipe.Stages[0].Name) {
			st := innerPipe.Stages[0]
			if len(st.Args) >= 1 && strings.EqualFold(st.Args[len(st.Args)-1].Value, "$psscriptroot") {
				if st.Name == "push-location" || st.Name == "pushd" {
					innerStack = append(innerStack, innerDir)
				}
				innerDir = baseDir
				continue
			}
			if kind, target, _, ok := harness.ParseDirCommand(st); ok {
				switch kind {
				case "pop":
					if len(innerStack) > 0 {
						innerDir = innerStack[len(innerStack)-1]
						innerStack = innerStack[:len(innerStack)-1]
					}
				case "cd", "push":
					joined := filepath.Clean(filepath.Join(innerDir, filepath.FromSlash(target)))
					if filepath.IsLocal(joined) {
						if kind == "push" {
							innerStack = append(innerStack, innerDir)
						}
						if joined == "." {
							innerDir = ""
						} else if harness.RealDirUnder(root, joined) {
							innerDir = joined
						}
					}
				}
			}
			continue
		}
		if !attachRustcSources(root, innerDir, innerPipe, scripts, opts) {
			return false
		}
		refs := findScriptRefs(innerPipe.Raw)
		if len(refs) == 0 {
			continue
		}
		if dataPipe, _ := isDataPipeline(innerPipe); dataPipe {
			continue
		}
		for _, ref := range refs {
			if ref[1] < len(innerPipe.Raw) && !strings.ContainsRune(" \t\r\n);,}", rune(innerPipe.Raw[ref[1]])) {
				continue
			}
			if skip, valid := isNonExecutingScriptRef(innerPipe, ref, root, innerDir); skip {
				if !valid {
					return false
				}
				continue
			}
			name := cleanScriptRefName(innerPipe.Raw[ref[0]:ref[1]])
			nestedRel, ok := scriptPath(root, innerDir, name, true)
			if !ok {
				return false
			}
			if _, seen := scripts[nestedRel]; seen {
				continue
			}
			if len(scripts) >= 4 {
				continue
			}
			if !loadPinnedScript(root, nestedRel, writes, opts, scripts, false) {
				return false
			}
		}
	}
	return true
}

// A literal replacement may mention imports and other script names. Keep
// the original text for risk checks and the reviewer. Only omit these file
// references when computing which programs would actually be executed.
func editOperands(cmd string) string {
	var out strings.Builder
	start := 0
	for _, m := range editLiteral.FindAllStringSubmatchIndex(cmd, -1) {
		tail := strings.TrimLeft(cmd[m[1]:], " \t")
		if !strings.HasPrefix(tail, ")") && !strings.HasPrefix(tail, ";") {
			continue
		}
		out.WriteString(cmd[start:m[2]])
		out.WriteString("''")
		start = m[1]
	}
	if start == 0 {
		return cmd
	}
	out.WriteString(cmd[start:])
	return out.String()
}

func findScriptRefs(s string) [][]int {
	raw := scriptRef.FindAllStringIndex(s, -1)
	if len(raw) == 0 {
		return nil
	}
	out := raw[:0]
	for _, m := range raw {
		name := cleanScriptRefName(s[m[0]:m[1]])
		if harness.IsDeclarationFile(name) {
			continue
		}
		out = append(out, m)
	}
	return out
}

func cleanScriptRefName(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimLeft(s, "(,")
	return strings.Trim(s, "'\"")
}

func scriptPath(root, dir, name string, allowParent bool) (string, bool) {
	if strings.HasPrefix(strings.ToLower(name), "file:") {
		return Relative(root, name)
	}
	if strings.ContainsAny(name, "$%?*[]{}\x60|&<>") || strings.HasPrefix(name, "~") || strings.HasPrefix(name, "-") {
		return "", false
	}
	slash := strings.ReplaceAll(name, `\`, "/")
	hasParent := false
	for _, part := range strings.Split(slash, "/") {
		if part == ".." {
			hasParent = true
			break
		}
	}
	if hasParent {
		if !allowParent || dir == "" || filepath.IsAbs(name) {
			return "", false
		}
		joined := filepath.Clean(filepath.Join(dir, filepath.FromSlash(slash)))
		if !filepath.IsLocal(joined) || joined == "." {
			return "", false
		}
		return Relative(root, joined)
	}
	if !filepath.IsAbs(name) {
		if !filepath.IsLocal(slash) {
			return "", false
		}
		name = filepath.Join(dir, filepath.FromSlash(slash))
	}
	return Relative(root, name)
}

// A missing Set-Location target can leave the shell in its prior folder.
// Allow a new file, but require a real directory chain without redirects.
func literalTarget(root, rel string, directory bool) bool {
	if directory {
		return harness.RealDirUnder(root, rel)
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return false
	}
	defer r.Close()
	for name := rel; name != "."; name = filepath.Dir(name) {
		info, err := r.Lstat(name)
		if name == rel {
			if os.IsNotExist(err) || err == nil && info.Mode().IsRegular() {
				continue
			}
			return false
		}
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return false
		}
	}
	return true
}

func isReadOnlyDataCommand(st harness.ShellCommand) bool {
	if st.CallOp || st.Uncertain || len(st.Redirects) > 0 {
		return false
	}
	switch st.Name {
	case "get-content", "gc", "type", "cat", "head", "tail", "more", "less", "wc",
		"format-hex", "get-filehash", "import-csv", "import-clixml",
		"select-string", "sls", "rg", "grep", "findstr",
		"get-item", "gi", "get-childitem", "gci", "dir", "ls",
		"test-path", "resolve-path", "get-itemproperty":
		return true
	}
	return false
}

func isGlobReadCommand(st harness.ShellCommand) bool {
	switch st.Name {
	case "select-string", "sls", "rg", "grep", "findstr", "get-childitem", "gci", "dir", "ls":
		return true
	}
	return false
}

var gitSystemDir = regexp.MustCompile(`(?i)(?:^|[\\/])(?:windows|program files(?: \(x86\))?|programdata)(?:$|[\\/])|^/(?:etc|usr|boot|root|var|dev|sys)(?:$|/)`)

func isReadOnlyGitCommand(st harness.ShellCommand) (ok bool, hasCrossDir bool) {
	if st.CallOp || st.Uncertain || len(st.Redirects) > 0 || st.Name != "git" || len(st.Args) == 0 {
		return false, false
	}
	idx := 0
	for idx < len(st.Args) {
		tok := st.Args[idx]
		if tok.Kind != harness.ShellTokWord {
			return false, false
		}
		if tok.Quote != '\'' && strings.ContainsAny(tok.Value, "$\x60") {
			return false, false
		}
		if tok.Quote == 0 && strings.HasPrefix(tok.Raw, "-") {
			switch tok.Raw {
			case "--no-pager", "-P", "--literal-pathspecs", "--no-optional-locks":
				idx++
				continue
			case "-C":
				if idx+1 >= len(st.Args) || st.Args[idx+1].Kind != harness.ShellTokWord {
					return false, false
				}
				dirTok := st.Args[idx+1]
				if dirTok.Quote != '\'' && strings.ContainsAny(dirTok.Value, "$\x60") {
					return false, false
				}
				dirVal := dirTok.Value
				if dirVal == "" || strings.HasPrefix(dirVal, "-") || strings.ContainsAny(dirVal, "$%?*[]\x60|&<>") ||
					sensitive.MatchString(dirVal) || secretAccess.MatchString(dirVal) || gitSystemDir.MatchString(strings.ReplaceAll(dirVal, `\`, "/")) {
					return false, false
				}
				hasCrossDir = true
				idx += 2
				continue
			case "--version", "-v":
				return idx == len(st.Args)-1, hasCrossDir
			default:
				return false, false
			}
		}
		break
	}
	if idx >= len(st.Args) {
		return false, false
	}
	sub := strings.ToLower(st.Args[idx].Value)
	rest := st.Args[idx+1:]
	for _, a := range rest {
		if a.Kind != harness.ShellTokWord {
			return false, false
		}
		if a.Quote != '\'' && strings.ContainsAny(a.Value, "$\x60") {
			return false, false
		}
		if a.Quote == 0 && strings.HasPrefix(a.Raw, "-") {
			lower := strings.ToLower(a.Raw)
			flag, _, _ := strings.Cut(lower, "=")
			switch flag {
			case "--ext-diff", "--textconv", "--output", "-o", "--exec", "--open-files-in-pager",
				"--upload-pack", "--config", "-c", "--no-index", "--delete", "-d", "-D", "-f", "--force":
				return false, false
			}
		}
	}
	switch sub {
	case "status", "diff", "log", "show", "grep", "rev-parse", "ls-files", "ls-tree",
		"cat-file", "describe", "shortlog", "blame", "version":
		return true, hasCrossDir
	case "branch":
		hasList := false
		for _, a := range rest {
			if a.Quote == 0 && strings.HasPrefix(a.Raw, "-") {
				lower := strings.ToLower(a.Raw)
				flag, _, _ := strings.Cut(lower, "=")
				switch flag {
				case "-a", "--all", "-r", "--remotes", "-v", "-vv", "--verbose", "--show-current",
					"--merged", "--no-merged", "--contains", "--points-at", "--sort", "--format",
					"--color", "--no-color", "--abbrev", "--no-abbrev", "-q", "--quiet":
				case "-l", "--list":
					hasList = true
				default:
					return false, false
				}
			} else if !hasList {
				return false, false
			}
		}
		return true, hasCrossDir
	case "tag":
		hasList := false
		for _, a := range rest {
			if a.Quote == 0 && strings.HasPrefix(a.Raw, "-") {
				lower := strings.ToLower(a.Raw)
				flag, _, _ := strings.Cut(lower, "=")
				switch flag {
				case "-l", "--list":
					hasList = true
				case "-n", "--sort", "--format", "--merged", "--no-merged", "--contains", "--points-at", "--color", "--no-color":
				default:
					return false, false
				}
			} else if !hasList {
				return false, false
			}
		}
		return len(rest) == 0 || hasList, hasCrossDir
	}
	return false, false
}

func isFileWriteCommand(st harness.ShellCommand) bool {
	if st.CallOp || st.AssignVar != "" || st.Uncertain || len(st.Redirects) > 0 {
		return false
	}
	switch st.Name {
	case "set-content", "sc", "add-content", "ac", "out-file":
		return len(st.Args) > 0
	}
	return false
}

func isNodeSyntaxCheck(st harness.ShellCommand) bool {
	if st.CallOp || st.AssignVar != "" || st.Uncertain || len(st.Redirects) > 0 || st.Name != "node" {
		return false
	}
	if len(st.Args) != 2 {
		return false
	}
	flag := st.Args[0]
	target := st.Args[1]
	if flag.Kind != harness.ShellTokWord || flag.Quote != 0 || (flag.Raw != "--check" && flag.Raw != "-c") {
		return false
	}
	if target.Kind != harness.ShellTokWord || target.Value == "" || strings.HasPrefix(target.Value, "-") {
		return false
	}
	return true
}

func isLiteralStringStage(st harness.ShellCommand) bool {
	if st.CallOp || st.AssignVar != "" || st.Uncertain || len(st.Redirects) > 0 || len(st.Tokens) != 1 {
		return false
	}
	tok := st.Tokens[0]
	if tok.Kind != harness.ShellTokWord {
		return false
	}
	if tok.Quote == '\'' {
		return true
	}
	return tok.Quote == '"' && !strings.ContainsAny(tok.Value, "$\x60")
}

var unsafeScriptBlockWords = []string{
	"iex", "invoke-", "start-", "stop-", "set-", "new-", "add-", "remove-", "clear-",
	"out-file", "copy-", "move-", "rename-", "cmd", "pwsh", "powershell", "node",
	"python", "bash", "sh", "curl", "wget", "irm", "iwr", "eval", "import", "require",
	"scriptblock", "system.", "io.file", "diagnostics.", "webclient", "httpclient",
	"net.", "reflection", "env:", "$env", "::new", "create(",
}

func safeReadOnlyScriptBlock(raw string) bool {
	if len(raw) < 2 || len(raw) > 512 || raw[0] != '{' || raw[len(raw)-1] != '}' {
		return false
	}
	body := raw[1 : len(raw)-1]
	if strings.ContainsAny(body, "\x00\x60&|;\r\n<>") || strings.Contains(body, "$(") {
		return false
	}
	if sensitive.MatchString(body) || secretAccess.MatchString(body) || destructive.MatchString(body) {
		return false
	}
	lower := strings.ToLower(body)
	for _, bad := range unsafeScriptBlockWords {
		if containsWordOrToken(lower, bad) {
			return false
		}
	}
	return true
}

func containsWordOrToken(s, needle string) bool {
	isIdent := func(c byte) bool {
		return c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-'
	}
	needLeft := isIdent(needle[0])
	needRight := needle[len(needle)-1] != '-' && isIdent(needle[len(needle)-1])
	for offset := 0; offset < len(s); {
		idx := strings.Index(s[offset:], needle)
		if idx < 0 {
			return false
		}
		pos := offset + idx
		end := pos + len(needle)
		leftOK := !needLeft || pos == 0 || !isIdent(s[pos-1])
		rightOK := !needRight || end == len(s) || !isIdent(s[end])
		if leftOK && rightOK {
			return true
		}
		offset = pos + 1
	}
	return false
}

func isSafeReadOnlyFilterStage(st harness.ShellCommand) (ok bool, unsafeBlock bool) {
	if st.CallOp || st.AssignVar != "" || st.Uncertain || len(st.Redirects) > 0 {
		return false, false
	}
	if strings.Contains(st.Raw, "\x60") || strings.Contains(st.Raw, "$(") {
		return false, false
	}
	switch st.Name {
	case "select-string", "sls", "select-object", "select",
		"sort-object", "sort", "group-object", "group",
		"measure-object", "measure", "format-table", "ft", "format-list", "fl",
		"out-string", "convertto-json", "convertfrom-json",
		"head", "tail", "wc", "grep", "findstr":
		if strings.ContainsAny(st.Raw, "{}&><") {
			return false, false
		}
		return true, false
	case "foreach-object", "foreach", "%", "where-object", "where", "?":
		if len(st.Args) == 0 {
			return false, false
		}
		hasBlock := false
		for _, a := range st.Args {
			if a.Kind == harness.ShellTokBlock {
				if hasBlock || !safeReadOnlyScriptBlock(a.Raw) {
					return false, true
				}
				hasBlock = true
				continue
			}
			if a.Kind != harness.ShellTokWord || strings.ContainsAny(a.Raw, "\x60&><") || strings.Contains(a.Raw, "$(") {
				return false, false
			}
		}
		return true, false
	}
	return false, false
}

func pipelineWritesFile(pipe harness.ShellPipeline) bool {
	for _, st := range pipe.Stages {
		if isFileWriteCommand(st) {
			return true
		}
		for _, r := range st.Redirects {
			if r.Write {
				return true
			}
		}
	}
	return false
}

func isDataPipeline(pipe harness.ShellPipeline) (ok bool, unsafeBlock bool) {
	if len(pipe.Stages) == 0 || len(pipe.Stages) > 6 {
		return false, false
	}
	s0 := pipe.Stages[0]
	if strings.Contains(s0.Raw, "\x60") || strings.Contains(s0.Raw, "$(") {
		return false, false
	}
	isGit, _ := isReadOnlyGitCommand(s0)
	if len(pipe.Stages) == 1 {
		if isReadOnlyDataCommand(s0) || isGit || isFileWriteCommand(s0) || isNodeSyntaxCheck(s0) || nodeRead.MatchString(s0.Raw) {
			return true, false
		}
		return false, false
	}
	// Multi-stage pipeline:
	// 1. Literal string or replaceRead piped directly to a file write sink.
	if len(pipe.Stages) == 2 && isFileWriteCommand(pipe.Stages[1]) {
		if isLiteralStringStage(s0) || isReadOnlyDataCommand(s0) || replaceRead.MatchString(s0.Raw) {
			return true, false
		}
		return false, false
	}
	if !isReadOnlyDataCommand(s0) && !isGit {
		return false, false
	}
	for i := 1; i < len(pipe.Stages); i++ {
		st := pipe.Stages[i]
		if !isGit && i == len(pipe.Stages)-1 && isFileWriteCommand(st) {
			return true, false
		}
		safe, badBlk := isSafeReadOnlyFilterStage(st)
		if !safe {
			return false, badBlk
		}
	}
	return true, false
}

func validGlobDataTarget(root, dir, name string) bool {
	if strings.HasPrefix(strings.ToLower(name), "file:") || strings.ContainsAny(name, "$%[]{}\x60|&<>") ||
		strings.HasPrefix(name, "~") || strings.HasPrefix(name, "-") ||
		sensitive.MatchString(name) || secretAccess.MatchString(name) {
		return false
	}
	slash := strings.ReplaceAll(name, `\`, "/")
	if filepath.IsAbs(name) || strings.HasPrefix(slash, "/") {
		return false
	}
	// Find static directory prefix before the first wildcard component.
	parts := strings.Split(slash, "/")
	var staticParts []string
	for _, p := range parts {
		if strings.ContainsAny(p, "*?") {
			break
		}
		staticParts = append(staticParts, p)
	}
	prefix := strings.Join(staticParts, "/")
	joined := filepath.Clean(filepath.Join(dir, filepath.FromSlash(prefix)))
	if !filepath.IsLocal(joined) {
		return false
	}
	if joined == "." {
		return true
	}
	return harness.RealDirUnder(root, joined)
}

func isDirStageName(name string) bool {
	switch name {
	case "set-location", "cd", "chdir", "sl", "push-location", "pushd", "pop-location", "popd":
		return true
	}
	return false
}

type dirFrame struct {
	dir       string
	errorStop bool
}

func stripFullLineComments(ext, script string) string {
	var prefix string
	switch strings.ToLower(ext) {
	case ".py", ".ps1", ".sh":
		prefix = "#"
	case ".js", ".cjs", ".mjs", ".ts", ".mts", ".cts":
		prefix = "//"
	default:
		return script
	}
	lines := strings.Split(script, "\n")
	changed := false
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), prefix) {
			lines[i] = ""
			changed = true
		}
	}
	if !changed {
		return script
	}
	return strings.Join(lines, "\n")
}

func scriptEvidence(root, cmd string, shell bool, writes map[string]string, opts OperationOptions) (map[string]string, bool) {
	scripts, detail := scriptEvidenceWithReason(root, cmd, shell, writes, opts)
	return scripts, detail == ""
}

func scriptEvidenceWithReason(root, cmd string, shell bool, writes map[string]string, opts OperationOptions) (map[string]string, string) {
	scripts := make(map[string]string)
	if !shell {
		return collectNonShellScriptsWithReason(root, cmd, writes, opts)
	}

	prog := harness.ParseShell(cmd)
	var dir string
	var dirErrorStop, globalErrorStop, written bool
	var dirStack []dirFrame

	for pi, pipe := range prog.Pipelines {
		if len(pipe.Stages) == 1 {
			st := pipe.Stages[0]
			if strings.EqualFold(st.AssignVar, "$erroractionpreference") && st.AssignOp == "=" {
				globalErrorStop = st.NameToken != nil && strings.EqualFold(st.NameToken.Value, "stop")
			}
		}

		// Check if any stage is a directory command (or contains dir command syntax).
		hasDir := false
		for _, st := range pipe.Stages {
			if isDirStageName(st.Name) {
				hasDir = true
				break
			}
		}
		if hasDir || pipelineHasRiskyDirChange(pipe) {
			if pipe.AfterUncertainBoundary || pipe.Separator == "&&" || pipe.Separator == "||" || len(pipe.Stages) != 1 {
				return nil, "dir_change_unsupported"
			}
			kind, target, cmdErrStop, ok := harness.ParseDirCommand(pipe.Stages[0])
			if !ok {
				return nil, "dir_change_unsupported"
			}
			if kind == "pop" {
				if len(dirStack) == 0 {
					return nil, "dir_change_unsupported"
				}
				top := dirStack[len(dirStack)-1]
				dirStack = dirStack[:len(dirStack)-1]
				dir, dirErrorStop = top.dir, top.errorStop
				continue
			}
			nextDir, ok := scriptPath(root, dir, target, dirErrorStop)
			if !ok || !literalTarget(root, nextDir, true) {
				return nil, "dir_change_unsupported"
			}
			nextIsAndAnd := pi+1 < len(prog.Pipelines) && prog.Pipelines[pi+1].Separator == "&&"
			if kind == "push" {
				dirStack = append(dirStack, dirFrame{dir: dir, errorStop: dirErrorStop})
			}
			dir = nextDir
			dirErrorStop = globalErrorStop || cmdErrStop || nextIsAndAnd
			continue
		}

		scanRaw := maskQuotedDataArgs(pipe)
		if dynamic.MatchString(scanRaw) {
			loads := fileImport.ReplaceAllString(scanRaw, "")
			if nodeCommand.MatchString(scanRaw) {
				loads = nodeBuiltin.ReplaceAllString(loads, "")
			}
			if dynamic.MatchString(loads) {
				return nil, "dynamic_import"
			}
		}

		if opts.AllowWorkspaceScripts {
			if !attachRustcSources(root, dir, pipe, scripts, opts) {
				return nil, "script_rustc_invalid"
			}
		}

		extMatches := findScriptExtMatches(scanRaw)
		refs := findScriptRefs(scanRaw)
		if len(refs) != len(extMatches) {
			return nil, "shell_uncertain"
		}
		if pipelineWritesFile(pipe) {
			written = true
		}
		if len(refs) == 0 {
			continue
		}
		if pipe.AfterUncertainBoundary {
			return nil, "shell_uncertain"
		}

		dataPipe, unsafeBlk := isDataPipeline(pipe)
		if unsafeBlk {
			return nil, "shell_uncertain"
		}
		isGit, gitCrossDir := false, false
		if dataPipe && len(pipe.Stages) > 0 {
			isGit, gitCrossDir = isReadOnlyGitCommand(pipe.Stages[0])
		}

		for _, ref := range refs {
			// Inspect the terminator without consuming it. Consecutive operands
			// can refer to the same file and need only one evidence entry.
			if ref[1] < len(scanRaw) && !strings.ContainsRune(" \t\r\n);,}", rune(scanRaw[ref[1]])) && !nodeRead.MatchString(pipe.Raw) {
				return nil, "shell_uncertain"
			}
			if isKnownWindowsCmdShim(root, dir, pipe, ref) {
				continue
			}
			name := cleanScriptRefName(scanRaw[ref[0]:ref[1]])
			if dataPipe {
				if isGit {
					if strings.HasPrefix(strings.ToLower(name), "file:") || strings.Contains(name, "..") ||
						sensitive.MatchString(name) || secretAccess.MatchString(name) {
						return nil, "script_path_invalid"
					}
					if !gitCrossDir && filepath.IsAbs(name) {
						if _, ok := Relative(root, name); !ok {
							return nil, "script_path_invalid"
						}
					}
					continue
				}
				if strings.ContainsAny(name, "*?") {
					if !isGlobReadCommand(pipe.Stages[0]) || !validGlobDataTarget(root, dir, name) {
						return nil, "script_path_invalid"
					}
					continue
				}
				if strings.HasPrefix(strings.ToLower(name), "file:") {
					return nil, "script_path_invalid"
				}
				rel, ok := scriptPath(root, dir, name, true)
				if !ok || !literalTarget(root, rel, false) {
					return nil, "script_path_invalid"
				}
				continue
			}
			if skip, valid := isNonExecutingScriptRef(pipe, ref, root, dir); skip {
				if !valid {
					return nil, "script_path_invalid"
				}
				continue
			}

			// A digest obtained before this command cannot attest a script
			// rewritten by the command itself.
			if written {
				return nil, "script_after_write"
			}
			rel, ok := scriptPath(root, dir, name, dirErrorStop)
			if !ok {
				return nil, "script_path_invalid"
			}
			if detail := loadPinnedScriptWithReason(root, rel, writes, opts, scripts, true); detail != "" {
				return nil, detail
			}
		}
	}
	return scripts, ""
}

func collectNonShellScriptsWithReason(root, cmd string, writes map[string]string, opts OperationOptions) (map[string]string, string) {
	scripts := make(map[string]string)
	if dynamic.MatchString(cmd) {
		loads := fileImport.ReplaceAllString(cmd, "")
		if nodeCommand.MatchString(cmd) {
			loads = nodeBuiltin.ReplaceAllString(loads, "")
		}
		if dynamic.MatchString(loads) {
			return nil, "dynamic_import"
		}
	}
	extMatches := findScriptExtMatches(cmd)
	refs := findScriptRefs(cmd)
	if len(refs) != len(extMatches) {
		return nil, "shell_uncertain"
	}
	for _, ref := range refs {
		if ref[1] < len(cmd) && !strings.ContainsRune(" \t\r\n);,", rune(cmd[ref[1]])) {
			return nil, "shell_uncertain"
		}
		name := cleanScriptRefName(cmd[ref[0]:ref[1]])
		rel, ok := scriptPath(root, "", name, false)
		if !ok {
			return nil, "script_path_invalid"
		}
		if detail := loadPinnedScriptWithReason(root, rel, writes, opts, scripts, false); detail != "" {
			return nil, detail
		}
	}
	return scripts, ""
}

func loadPinnedScript(root, rel string, writes map[string]string, opts OperationOptions, scripts map[string]string, recurse bool) bool {
	return loadPinnedScriptWithReason(root, rel, writes, opts, scripts, recurse) == ""
}

func loadPinnedScriptWithReason(root, rel string, writes map[string]string, opts OperationOptions, scripts map[string]string, recurse bool) string {
	if _, seen := scripts[rel]; seen {
		return ""
	}
	if len(scripts) >= 4 {
		return "script_limit_exceeded"
	}
	if opts.AllowRead != nil && !opts.AllowRead(rel) {
		return "script_read_denied"
	}
	var script string
	var detail string
	if want := writes[rel]; want != "" {
		script, detail = readScriptReason(root, rel, want)
	} else if opts.AllowWorkspaceScripts {
		script, detail = readWorkspaceScriptReason(root, rel)
	} else {
		detail = "script_unseen"
	}
	if detail != "" {
		return detail
	}
	if detail := scriptContentDetail(root, rel, script, opts.AllowWorkspaceScripts); detail != "" {
		return detail
	}
	scripts[rel] = script
	if recurse {
		if !attachNestedPowerShellEvidence(root, rel, script, writes, opts, scripts) {
			return "script_unreadable"
		}
	}
	return ""
}

func scriptContentDetail(root, rel, script string, allowWorkspace bool) string {
	ext := strings.ToLower(filepath.Ext(rel))
	if hasSensitiveContent(script) || secretAccess.MatchString(script) {
		return "script_sensitive"
	}
	if hasDestructiveScript(ext, stripFullLineComments(ext, script)) {
		return "script_destructive"
	}
	switch ext {
	case ".js", ".cjs", ".mjs", ".ts", ".mts", ".cts":
		if dynamic.MatchString(stripSafeNodeRequires(root, rel, script, allowWorkspace)) {
			return "script_dynamic_import"
		}
	case ".py":
		if hasPythonDynamicImport(script) {
			return "script_dynamic_import"
		}
	default:
		if dynamic.MatchString(script) {
			return "script_dynamic_import"
		}
	}
	return ""
}
