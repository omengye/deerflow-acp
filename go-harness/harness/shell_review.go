package harness

import (
	"regexp"
	"sort"
	"strings"
)

var (
	hereStart         = regexp.MustCompile(`@['"][ \t]*\r?\n`)
	safeSyntaxArg     = regexp.MustCompile(`(?i)^[a-z0-9_.][a-z0-9_ ./\\-]*$`)
	readScriptExtList = []string{".ps1", ".bat", ".cmd", ".sh"}
)

type textReplacement struct {
	start int
	end   int
	repl  string
}

// ShellReviewText projects direct, literal PowerShell data operands out of
// command inspection. Keep raw arguments for rules, credentials, dispatch and
// the reviewer's evidence. Never run this projection as a command.
func ShellReviewText(cmd string) string {
	return shellReviewText(cmd, false)
}

func shellReviewText(cmd string, risk bool) string {
	if strings.ContainsAny(cmd, "\x00‘’“”") || strings.ContainsRune(strings.ReplaceAll(cmd, "\r\n", ""), '\r') {
		return cmd
	}
	prog := ParseShell(cmd)
	var edits []textReplacement

	for _, pipe := range prog.Pipelines {
		if pipe.AfterUncertainBoundary {
			break
		}
		// PowerShell requires the closing marker at the start of a line.
		// Skip the body only if it is directly piped to a file sink. An
		// assignment, interpreter, or expandable body may execute its input.
		if len(pipe.Stages) >= 2 && len(pipe.Stages[0].Tokens) == 1 && pipe.Stages[0].Tokens[0].Kind == ShellTokHereString && !pipe.Stages[0].Uncertain {
			hs := pipe.Stages[0].Tokens[0]
			sink := pipe.Stages[1]
			if isFileSinkName(sink.Name) && len(sink.Args) > 0 &&
				strings.HasSuffix(hs.Raw, string(hs.Quote)+"@") &&
				strings.IndexByte(hs.Value, hs.Quote) < 0 &&
				(hs.Quote == '\'' || !hs.Expandable) {
				edits = append(edits, textReplacement{start: hs.Start, end: hs.End, repl: "'literal'"})
			}
		}

		for _, stage := range pipe.Stages {
			if stage.Uncertain || stage.NameToken == nil {
				continue
			}
			switch stage.Name {
			case "select-string", "sls":
				edits = append(edits, projectSelectString(stage, risk)...)
			case "rg", "grep", "findstr", "git":
				edits = append(edits, projectSearchCommandPatterns(stage, risk)...)
			case "format-hex", "get-content", "gc", "type", "cat":
				if !risk {
					continue
				}
				if stage.Name == "format-hex" {
					edits = append(edits, textReplacement{start: stage.NameToken.Start, end: stage.NameToken.End, repl: "read-hex"})
				}
				edits = append(edits, projectReadScriptOperands(stage)...)
			case "node":
				if !risk || stage.AssignVar != "" || stage.CallOp || len(stage.Redirects) > 0 {
					continue
				}
				if len(stage.Args) == 2 && stage.Args[0].Kind == ShellTokWord && stage.Args[0].Raw == "--check" &&
					stage.Args[1].Kind == ShellTokWord && isSafeSyntaxTarget(stage.Args[1]) {
					edits = append(edits, textReplacement{start: stage.NameToken.Start, end: stage.NameToken.End, repl: "syntax-check"})
				}
			}
		}
	}

	if len(edits) == 0 {
		return cmd
	}
	sort.Slice(edits, func(i, j int) bool { return edits[i].start < edits[j].start })
	var out strings.Builder
	pos := 0
	for _, e := range edits {
		if e.start < pos || e.end > len(cmd) || e.start > e.end {
			continue
		}
		out.WriteString(cmd[pos:e.start])
		out.WriteString(e.repl)
		pos = e.end
	}
	out.WriteString(cmd[pos:])
	return out.String()
}

func isFileSinkName(name string) bool {
	switch name {
	case "set-content", "add-content", "out-file":
		return true
	}
	return false
}

func isSafeSyntaxTarget(tok ShellToken) bool {
	val := tok.Value
	if val == "" || strings.Contains(val, "..") || strings.ContainsAny(val, "$\x60*?%") {
		return false
	}
	if tok.Quote == 0 && strings.ContainsRune(val, ' ') {
		return false
	}
	return safeSyntaxArg.MatchString(val)
}

func isReadScriptFileLiteral(tok ShellToken) bool {
	if tok.Kind != ShellTokWord || tok.Quote != 0 {
		return false
	}
	v := tok.Raw
	if v == "" || strings.HasPrefix(v, "-") || strings.Contains(v, "..") ||
		strings.ContainsAny(v, "$\x60*?%\"';|&\r\n") ||
		sensitiveResource.MatchString(v) || systemPath.MatchString(v) {
		return false
	}
	lower := strings.ToLower(v)
	for _, ext := range readScriptExtList {
		if strings.HasSuffix(lower, ext) {
			return true
		}
	}
	return false
}

func projectReadScriptOperands(stage ShellCommand) []textReplacement {
	var edits []textReplacement
	skipValue := false
	for _, tok := range stage.Args {
		if tok.Kind != ShellTokWord {
			return nil
		}
		if skipValue {
			skipValue = false
			continue
		}
		if tok.Quote == 0 && strings.HasPrefix(tok.Raw, "-") {
			switch strings.ToLower(tok.Raw) {
			case "-encoding", "-totalcount", "-first", "-head", "-tail", "-readcount", "-erroraction", "-ea", "-delimiter", "-count", "-offset":
				skipValue = true
			}
			continue
		}
		if isReadScriptFileLiteral(tok) {
			edits = append(edits, textReplacement{start: tok.Start, end: tok.End, repl: "'" + tok.Raw + "'"})
		}
	}
	return edits
}

func safePatternLiteral(raw, value string, quote byte) bool {
	if quote != '\'' && quote != '"' {
		return false
	}
	if value == "" || len(value) > 256 || strings.ContainsAny(value, "\x00$\x60\r\n") {
		return false
	}
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return !sensitiveResource.MatchString(raw) && !systemPath.MatchString(raw)
}

func projectSearchCommandPatterns(stage ShellCommand, risk bool) []textReplacement {
	if stage.CallOp || stage.Uncertain || len(stage.Redirects) > 0 {
		return nil
	}
	switch stage.Name {
	case "rg", "grep":
		return projectGrepLikePatterns(stage.Args, risk)
	case "findstr":
		return projectFindstrPatterns(stage.Args, risk)
	case "git":
		return projectGitSearchPatterns(stage.Args)
	}
	return nil
}

func projectGrepLikePatterns(args []ShellToken, risk bool) []textReplacement {
	hasExplicit := false
	for _, tok := range args {
		if tok.Kind == ShellTokWord && tok.Quote == 0 {
			if tok.Raw == "-e" || tok.Raw == "--regexp" || strings.HasPrefix(tok.Raw, "--regexp=") {
				hasExplicit = true
				break
			}
		}
	}
	var edits []textReplacement
	expectPattern := false
	skipValue := false
	positionalPattern := !hasExplicit
	endOfOpts := false
	for _, tok := range args {
		if tok.Kind != ShellTokWord {
			return nil
		}
		if skipValue {
			skipValue = false
			continue
		}
		if expectPattern {
			expectPattern = false
			if safePatternLiteral(tok.Raw, tok.Value, tok.Quote) {
				edits = append(edits, textReplacement{start: tok.Start, end: tok.End, repl: "'pattern'"})
			}
			continue
		}
		if !endOfOpts && tok.Quote == 0 && tok.Raw == "--" {
			endOfOpts = true
			continue
		}
		if !endOfOpts && tok.Quote == 0 && strings.HasPrefix(tok.Raw, "-") {
			switch tok.Raw {
			case "-e", "--regexp":
				expectPattern = true
			case "-g", "--glob", "--iglob", "-t", "--type", "-T", "--type-not",
				"-A", "-B", "-C", "-m", "--max-count", "--include", "--exclude", "--exclude-dir",
				"-f", "--file", "--color", "--max-depth", "--threads", "-j":
				skipValue = true
			default:
				if strings.HasPrefix(tok.Raw, "--regexp=") {
					val := strings.TrimPrefix(tok.Raw, "--regexp=")
					if len(val) >= 2 && (val[0] == '\'' || val[0] == '"') && val[len(val)-1] == val[0] {
						if safePatternLiteral(val, val[1:len(val)-1], val[0]) {
							eq := strings.IndexByte(tok.Raw, '=')
							edits = append(edits, textReplacement{start: tok.Start + eq + 1, end: tok.End, repl: "'pattern'"})
						}
					}
				}
			}
			continue
		}
		if positionalPattern {
			positionalPattern = false
			if safePatternLiteral(tok.Raw, tok.Value, tok.Quote) {
				edits = append(edits, textReplacement{start: tok.Start, end: tok.End, repl: "'pattern'"})
			}
			continue
		}
		if risk && isReadScriptFileLiteral(tok) {
			edits = append(edits, textReplacement{start: tok.Start, end: tok.End, repl: "'" + tok.Raw + "'"})
		}
	}
	return edits
}

func projectFindstrPatterns(args []ShellToken, risk bool) []textReplacement {
	hasExplicit := false
	for _, tok := range args {
		if tok.Kind == ShellTokWord && tok.Quote == 0 && len(tok.Raw) >= 3 && (tok.Raw[0] == '/' || tok.Raw[0] == '-') &&
			(tok.Raw[1] == 'c' || tok.Raw[1] == 'C') && tok.Raw[2] == ':' {
			hasExplicit = true
			break
		}
	}
	var edits []textReplacement
	positionalPattern := !hasExplicit
	for _, tok := range args {
		if tok.Kind != ShellTokWord {
			return nil
		}
		if tok.Quote == 0 && len(tok.Raw) >= 2 && (tok.Raw[0] == '/' || tok.Raw[0] == '-') {
			lower := strings.ToLower(tok.Raw)
			if strings.HasPrefix(lower, "/c:") || strings.HasPrefix(lower, "-c:") {
				val := tok.Raw[3:]
				if len(val) >= 2 && (val[0] == '\'' || val[0] == '"') && val[len(val)-1] == val[0] {
					if safePatternLiteral(val, val[1:len(val)-1], val[0]) {
						edits = append(edits, textReplacement{start: tok.Start + 3, end: tok.End, repl: "'pattern'"})
					}
				}
			}
			continue
		}
		if positionalPattern {
			positionalPattern = false
			if safePatternLiteral(tok.Raw, tok.Value, tok.Quote) {
				edits = append(edits, textReplacement{start: tok.Start, end: tok.End, repl: "'pattern'"})
			}
			continue
		}
		if risk && isReadScriptFileLiteral(tok) {
			edits = append(edits, textReplacement{start: tok.Start, end: tok.End, repl: "'" + tok.Raw + "'"})
		}
	}
	return edits
}

func projectGitSearchPatterns(args []ShellToken) []textReplacement {
	idx := 0
	for idx < len(args) {
		tok := args[idx]
		if tok.Kind != ShellTokWord {
			return nil
		}
		if tok.Quote == 0 && strings.HasPrefix(tok.Raw, "-") {
			switch tok.Raw {
			case "--no-pager", "-P", "--literal-pathspecs", "--no-optional-locks":
				idx++
				continue
			case "-C":
				idx += 2
				continue
			default:
				return nil
			}
		}
		break
	}
	if idx >= len(args) {
		return nil
	}
	sub := strings.ToLower(args[idx].Value)
	rest := args[idx+1:]
	switch sub {
	case "grep":
		return projectGrepLikePatterns(rest, false)
	case "log", "show":
		var edits []textReplacement
		expectPattern := false
		for _, tok := range rest {
			if tok.Kind != ShellTokWord {
				return nil
			}
			if expectPattern {
				expectPattern = false
				if safePatternLiteral(tok.Raw, tok.Value, tok.Quote) {
					edits = append(edits, textReplacement{start: tok.Start, end: tok.End, repl: "'pattern'"})
				}
				continue
			}
			if tok.Quote == 0 {
				if tok.Raw == "--grep" || tok.Raw == "-S" || tok.Raw == "-G" {
					expectPattern = true
					continue
				}
				if strings.HasPrefix(tok.Raw, "--grep=") {
					val := strings.TrimPrefix(tok.Raw, "--grep=")
					if len(val) >= 2 && (val[0] == '\'' || val[0] == '"') && val[len(val)-1] == val[0] {
						if safePatternLiteral(val, val[1:len(val)-1], val[0]) {
							eq := strings.IndexByte(tok.Raw, '=')
							edits = append(edits, textReplacement{start: tok.Start + eq + 1, end: tok.End, repl: "'pattern'"})
						}
					}
				}
			}
		}
		return edits
	}
	return nil
}

func projectSelectString(stage ShellCommand, risk bool) []textReplacement {
	hasNamedPattern := false
	for _, tok := range stage.Args {
		if tok.Kind == ShellTokWord && tok.Quote == 0 && strings.HasPrefix(tok.Raw, "-") {
			if param, _ := selectStringParameter(tok.Raw); param == "-pattern" {
				hasNamedPattern = true
				break
			}
		}
	}
	var edits []textReplacement
	positionalPattern := !hasNamedPattern
	expectPattern := false
	expectPath := false
	skipValue := false
	for _, tok := range stage.Args {
		if tok.Kind != ShellTokWord {
			return nil
		}
		if skipValue {
			skipValue = false
			continue
		}
		if expectPattern {
			expectPattern = false
			if safePatternLiteral(tok.Raw, tok.Value, tok.Quote) {
				edits = append(edits, textReplacement{start: tok.Start, end: tok.End, repl: "'pattern'"})
			}
			continue
		}
		if expectPath {
			expectPath = false
			if risk && isReadScriptFileLiteral(tok) {
				edits = append(edits, textReplacement{start: tok.Start, end: tok.End, repl: "'" + tok.Raw + "'"})
			}
			continue
		}
		if tok.Quote == 0 && strings.HasPrefix(tok.Raw, "-") {
			param, attached := selectStringParameter(tok.Raw)
			switch param {
			case "-pattern":
				if attached == "" {
					expectPattern = true
				} else if len(attached) >= 2 && (attached[0] == '\'' || attached[0] == '"') && attached[len(attached)-1] == attached[0] {
					val := attached[1 : len(attached)-1]
					if safePatternLiteral(attached, val, attached[0]) {
						colon := strings.IndexByte(tok.Raw, ':')
						if colon >= 0 {
							edits = append(edits, textReplacement{start: tok.Start + colon + 1, end: tok.End, repl: "'pattern'"})
						}
					}
				}
				continue
			case "-path":
				if attached == "" {
					expectPath = true
				} else if risk {
					colon := strings.IndexByte(tok.Raw, ':')
					if colon >= 0 {
						attTok := ShellToken{Kind: ShellTokWord, Raw: attached, Value: attached, Start: tok.Start + colon + 1, End: tok.End}
						if isReadScriptFileLiteral(attTok) {
							edits = append(edits, textReplacement{start: attTok.Start, end: attTok.End, repl: "'" + attached + "'"})
						}
					}
				}
				continue
			}
			switch strings.ToLower(tok.Raw) {
			case "-inputobject", "-context", "-culture", "-encoding", "-erroraction", "-ea":
				skipValue = true
			case "-simplematch", "-casesensitive", "-quiet", "-allmatches", "-notmatch", "-list", "-noemphasis":
			default:
				// Do not project patterns if Select-String uses an unrecognized flag.
				return nil
			}
			continue
		}
		if positionalPattern {
			positionalPattern = false
			if safePatternLiteral(tok.Raw, tok.Value, tok.Quote) {
				edits = append(edits, textReplacement{start: tok.Start, end: tok.End, repl: "'pattern'"})
			}
			continue
		}
		if risk && isReadScriptFileLiteral(tok) {
			edits = append(edits, textReplacement{start: tok.Start, end: tok.End, repl: "'" + tok.Raw + "'"})
		}
	}
	return edits
}
