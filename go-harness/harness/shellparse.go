package harness

import (
	"os"
	"path/filepath"
	"strings"
)

// ShellTokenKind identifies lexical elements recognized by ParseShell.
type ShellTokenKind int

const (
	ShellTokWord ShellTokenKind = iota
	ShellTokHereString
	ShellTokRedirect
	ShellTokMergeRedirect
	ShellTokBlock
)

// ShellToken is a single lexical element with byte offsets into the raw command.
type ShellToken struct {
	Kind       ShellTokenKind
	Raw        string
	Value      string
	Quote      byte
	Start      int
	End        int
	Expandable bool
}

// ShellRedirect represents an explicit file redirection on a pipeline stage.
type ShellRedirect struct {
	Op     string
	Write  bool
	Target *ShellToken
	Start  int
	End    int
}

// ShellCommand represents one stage in a shell pipeline.
type ShellCommand struct {
	Raw       string
	Start     int
	End       int
	CallOp    bool
	AssignVar string
	AssignOp  string
	Name      string
	RawName   string
	NameToken *ShellToken
	Args      []ShellToken
	Redirects []ShellRedirect
	Tokens    []ShellToken
	Uncertain bool
}

// ShellPipeline represents one pipeline separated by ;, \n, &&, ||, or &.
type ShellPipeline struct {
	Separator              string
	Stages                 []ShellCommand
	Raw                    string
	Start                  int
	End                    int
	AfterUncertainBoundary bool
}

// ShellProgram is the structured parse of a shell command line.
type ShellProgram struct {
	Raw           string
	Pipelines     []ShellPipeline
	HasHereString bool
	Uncertain     bool
}

// IsDeclarationFile reports whether path is a TypeScript declaration file
// (.d.ts, .d.mts, .d.cts), which is type metadata rather than executable code.
func IsDeclarationFile(path string) bool {
	lower := strings.ToLower(strings.TrimSpace(path))
	return strings.HasSuffix(lower, ".d.ts") ||
		strings.HasSuffix(lower, ".d.mts") ||
		strings.HasSuffix(lower, ".d.cts")
}

// RealDirUnder verifies that every component of rel under cwd exists as a real
// non-symlink directory using os.OpenRoot.
func RealDirUnder(cwd, rel string) bool {
	if !filepath.IsAbs(cwd) {
		return false
	}
	clean := filepath.Clean(filepath.FromSlash(strings.ReplaceAll(rel, `\`, "/")))
	if clean == "." || !filepath.IsLocal(clean) {
		return false
	}
	root, err := os.OpenRoot(cwd)
	if err != nil {
		return false
	}
	defer root.Close()
	for name := clean; name != "."; name = filepath.Dir(name) {
		info, err := root.Lstat(name)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return false
		}
	}
	return true
}

// ParseShell lexes and parses a PowerShell or POSIX shell command string into
// pipelines and stages without executing any code. Any ambiguous or unclosed
// syntax sets Uncertain (fail-closed).
func ParseShell(cmd string) ShellProgram {
	return parseShellAt(cmd, 0, false)
}

func parseShellAt(cmd string, baseOffset int, initialUncertainBoundary bool) ShellProgram {
	prog := ShellProgram{Raw: cmd}
	if strings.ContainsAny(cmd, "\x00‘’“”") || strings.ContainsRune(strings.ReplaceAll(cmd, "\r\n", ""), '\r') {
		prog.Uncertain = true
	}

	type rawStage struct {
		start     int
		end       int
		callOp    bool
		tokens    []ShellToken
		uncertain bool
	}
	type rawPipe struct {
		sep       string
		start     int
		end       int
		stages    []rawStage
		afterUnc  bool
		uncertain bool
	}

	var pipes []rawPipe
	afterUnc := initialUncertainBoundary
	curPipe := rawPipe{sep: "", start: -1, afterUnc: afterUnc}
	curStage := rawStage{start: -1}

	flushStage := func(end int) {
		if curStage.start < 0 && len(curStage.tokens) == 0 && !curStage.callOp {
			return
		}
		if curStage.start < 0 {
			curStage.start = end
		}
		curStage.end = end
		curPipe.stages = append(curPipe.stages, curStage)
		curStage = rawStage{start: -1}
	}

	flushPipe := func(end int, nextSep string) {
		flushStage(end)
		if len(curPipe.stages) > 0 {
			if curPipe.start < 0 {
				curPipe.start = curPipe.stages[0].start
			}
			curPipe.end = end
			pipes = append(pipes, curPipe)
		}
		curPipe = rawPipe{sep: nextSep, start: -1, afterUnc: afterUnc}
	}

	addToken := func(tok ShellToken) {
		localStart := tok.Start - baseOffset
		if curPipe.start < 0 {
			curPipe.start = localStart
		}
		if curStage.start < 0 {
			curStage.start = localStart
		}
		curStage.tokens = append(curStage.tokens, tok)
	}

	n := len(cmd)
	for i := 0; i < n; {
		c := cmd[i]
		if c == ' ' || c == '\t' || c == '\r' {
			i++
			continue
		}
		// Comments (unquoted #). A standalone full-line comment (first
		// non-whitespace character on its line, not a PowerShell #requires
		// directive) is inert in both PowerShell and POSIX shells; inline
		// comments after tokens remain an uncertain boundary.
		if c == '#' {
			standalone := len(curStage.tokens) == 0 && !curStage.callOp && len(curPipe.stages) == 0 &&
				!strings.HasPrefix(strings.ToLower(cmd[i:]), "#requires")
			if standalone {
				for k := i - 1; k >= 0 && cmd[k] != '\n'; k-- {
					if cmd[k] != ' ' && cmd[k] != '\t' && cmd[k] != '\r' {
						standalone = false
						break
					}
				}
			}
			if !standalone {
				prog.Uncertain = true
				curPipe.uncertain = true
				afterUnc = true
				curPipe.afterUnc = true
			}
			for i < n && cmd[i] != '\n' {
				i++
			}
			continue
		}
		// Backtick escapes mark an uncertain boundary.
		if c == '`' {
			prog.Uncertain = true
			curPipe.uncertain = true
			afterUnc = true
			curPipe.afterUnc = true
		}
		// Separators: ; \n && || | &
		switch c {
		case ';', '\n':
			flushPipe(i, string(c))
			i++
			continue
		case '|':
			if i+1 < n && cmd[i+1] == '|' {
				flushPipe(i, "||")
				i += 2
				continue
			}
			flushStage(i)
			if curPipe.start < 0 {
				curPipe.start = i
			}
			i++
			continue
		case '&':
			if i+1 < n && cmd[i+1] == '&' {
				flushPipe(i, "&&")
				i += 2
				continue
			}
			// PowerShell call operator `&` at the start of a stage.
			if len(curStage.tokens) == 0 && !curStage.callOp {
				if curPipe.start < 0 {
					curPipe.start = i
				}
				curStage.start = i
				curStage.callOp = true
				i++
				continue
			}
			// Mid-command or trailing `&` is a separator and ambiguous.
			prog.Uncertain = true
			curPipe.uncertain = true
			flushPipe(i, "&")
			i++
			continue
		}

		// PowerShell here-string at token start: @' or @" followed by [ \t]*\r?\n
		if tok, next, ok, closed := scanHereString(cmd, i, baseOffset); ok {
			prog.HasHereString = true
			if !closed {
				prog.Uncertain = true
				curStage.uncertain = true
			}
			addToken(tok)
			i = next
			continue
		}

		// Merge redirections: 2>&1, 1>&2, 3>&1, *>&1
		if tok, next, ok := scanMergeRedirect(cmd, i, baseOffset); ok {
			addToken(tok)
			i = next
			continue
		}

		// File redirections: >, >>, <, 1>, 1>>, 2>, 2>>, *>
		if tok, next, ok := scanFileRedirect(cmd, i, baseOffset); ok {
			addToken(tok)
			i = next
			continue
		}

		// Balanced scriptblock { ... } at token start.
		if c == '{' {
			tok, next, closed, hasHere, hasUnc := scanBlock(cmd, i, baseOffset)
			if hasHere {
				prog.HasHereString = true
			}
			if !closed || hasUnc {
				prog.Uncertain = true
				curStage.uncertain = true
			}
			addToken(tok)
			i = next
			continue
		}

		// Quoted string at token start.
		if c == '\'' || c == '"' {
			tok, next, closed, hasBacktick := scanQuotedToken(cmd, i, baseOffset)
			if !closed {
				prog.Uncertain = true
				curStage.uncertain = true
			}
			if hasBacktick {
				prog.Uncertain = true
				curPipe.uncertain = true
				afterUnc = true
				curPipe.afterUnc = true
			}
			addToken(tok)
			i = next
			continue
		}

		// General word token (may contain attached quotes like -Path:'a b',
		// or embedded here-strings like .Replace("a",@'\n...\n'@)).
		tok, next, wordHasHere, wordUnc, wordBacktick := scanWordToken(cmd, i, baseOffset)
		if wordHasHere {
			prog.HasHereString = true
		}
		if wordUnc {
			prog.Uncertain = true
			curStage.uncertain = true
		}
		if wordBacktick {
			prog.Uncertain = true
			curPipe.uncertain = true
			afterUnc = true
			curPipe.afterUnc = true
		}
		addToken(tok)
		i = next
	}
	flushPipe(n, "")

	for _, rp := range pipes {
		sp := buildPipeline(cmd, baseOffset, rp.sep, rp.start, rp.end, rp.afterUnc, rp.uncertain, func() []ShellCommand {
			stages := make([]ShellCommand, 0, len(rp.stages))
			for _, rs := range rp.stages {
				sc := buildCommand(cmd, baseOffset, rs.start, rs.end, rs.callOp, rs.tokens, rs.uncertain)
				if sc.Uncertain {
					prog.Uncertain = true
				}
				stages = append(stages, sc)
			}
			return stages
		}())

		// Unwrap PowerShell `try { ... } finally { ... }` (and `catch`) so
		// directory-stack tracking and script checks inspect inner statements.
		if unwrapped, ok := unwrapTryPipeline(sp, &prog); ok {
			prog.Pipelines = append(prog.Pipelines, unwrapped...)
			continue
		}
		prog.Pipelines = append(prog.Pipelines, sp)
	}
	return prog
}

func buildPipeline(cmd string, baseOffset int, sep string, start, end int, afterUnc, uncertain bool, stages []ShellCommand) ShellPipeline {
	raw := ""
	if start >= 0 && end >= start && end <= len(cmd) {
		raw = strings.TrimSpace(cmd[start:end])
	}
	_ = uncertain
	return ShellPipeline{
		Separator:              sep,
		Stages:                 stages,
		Raw:                    raw,
		Start:                  baseOffset + max(start, 0),
		End:                    baseOffset + max(end, 0),
		AfterUncertainBoundary: afterUnc,
	}
}

func buildCommand(cmd string, baseOffset int, start, end int, callOp bool, rawTokens []ShellToken, uncertain bool) ShellCommand {
	sc := ShellCommand{
		Start:     baseOffset + max(start, 0),
		End:       baseOffset + max(end, 0),
		CallOp:    callOp,
		Uncertain: uncertain,
	}
	if start >= 0 && end >= start && end <= len(cmd) {
		sc.Raw = strings.TrimSpace(cmd[start:end])
	}
	// Expand leading `$var=rest` into assignment metadata + command tokens.
	tokens := rawTokens
	if !callOp && len(tokens) > 0 && tokens[0].Kind == ShellTokWord && tokens[0].Quote == 0 {
		if varName, op, restTok, split := splitLeadingAssignment(tokens); split {
			sc.AssignVar = varName
			sc.AssignOp = op
			if restTok != nil {
				expanded := make([]ShellToken, 0, len(tokens))
				expanded = append(expanded, *restTok)
				expanded = append(expanded, tokens[1:]...)
				tokens = expanded
			} else if len(tokens) >= 2 && tokens[1].Kind == ShellTokWord && tokens[1].Quote == 0 && tokens[1].Raw == op {
				tokens = tokens[2:]
			} else {
				tokens = tokens[1:]
			}
		}
	}
	sc.Tokens = tokens

	// Extract redirects and separate command name from args.
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		switch tok.Kind {
		case ShellTokMergeRedirect:
			continue
		case ShellTokRedirect:
			redir := ShellRedirect{
				Op:    tok.Raw,
				Write: tok.Raw != "<",
				Start: tok.Start,
				End:   tok.End,
			}
			if i+1 < len(tokens) && tokens[i+1].Kind == ShellTokWord {
				target := tokens[i+1]
				redir.Target = &target
				redir.End = target.End
				i++
			} else {
				sc.Uncertain = true
			}
			sc.Redirects = append(sc.Redirects, redir)
			continue
		case ShellTokHereString:
			if sc.NameToken != nil {
				sc.Args = append(sc.Args, tok)
			}
			continue
		}
		if sc.NameToken == nil {
			t := tok
			sc.NameToken = &t
			sc.RawName = tok.Raw
			sc.Name = normalizeCommandName(tok.Value)
		} else {
			sc.Args = append(sc.Args, tok)
		}
	}
	return sc
}

func normalizeCommandName(name string) string {
	lower := strings.ToLower(name)
	if idx := strings.LastIndexAny(lower, `/\`); idx >= 0 {
		lower = lower[idx+1:]
	}
	return strings.TrimSuffix(lower, ".exe")
}

func isSimplePSVar(s string) bool {
	if len(s) < 2 || s[0] != '$' {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		isLetter := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 1 && !isLetter {
			return false
		}
		if !isLetter && !isDigit {
			return false
		}
	}
	return true
}

func splitLeadingAssignment(tokens []ShellToken) (varName, op string, rest *ShellToken, ok bool) {
	t0 := tokens[0]
	// Form 1: `$var = ...` (separate tokens)
	if isSimplePSVar(t0.Raw) && len(tokens) >= 2 && tokens[1].Kind == ShellTokWord && tokens[1].Quote == 0 {
		switch tokens[1].Raw {
		case "=", "+=", "-=", "*=", "/=":
			return t0.Raw, tokens[1].Raw, nil, true
		}
	}
	// Form 2: `$var=value` or `$var+=value` (joined in one token)
	eq := strings.IndexByte(t0.Raw, '=')
	if eq <= 1 {
		return "", "", nil, false
	}
	if eq+1 < len(t0.Raw) && t0.Raw[eq+1] == '=' {
		return "", "", nil, false
	}
	lhs := t0.Raw[:eq]
	assignOp := "="
	if len(lhs) > 2 && strings.ContainsRune("+-*/", rune(lhs[len(lhs)-1])) {
		assignOp = string(lhs[len(lhs)-1]) + "="
		lhs = lhs[:len(lhs)-1]
	}
	if !isSimplePSVar(lhs) {
		return "", "", nil, false
	}
	rhsRaw := t0.Raw[eq+1:]
	if rhsRaw == "" {
		return lhs, assignOp, nil, true
	}
	rhsStart := t0.Start + eq + 1
	rhsVal := rhsRaw
	var quote byte
	if len(rhsRaw) >= 2 && (rhsRaw[0] == '\'' || rhsRaw[0] == '"') && rhsRaw[len(rhsRaw)-1] == rhsRaw[0] {
		quote = rhsRaw[0]
		rhsVal = rhsRaw[1 : len(rhsRaw)-1]
	}
	return lhs, assignOp, &ShellToken{
		Kind:  ShellTokWord,
		Raw:   rhsRaw,
		Value: rhsVal,
		Quote: quote,
		Start: rhsStart,
		End:   t0.End,
	}, true
}

func unwrapTryPipeline(sp ShellPipeline, prog *ShellProgram) ([]ShellPipeline, bool) {
	if len(sp.Stages) != 1 {
		return nil, false
	}
	st := sp.Stages[0]
	if st.CallOp || st.AssignVar != "" || st.Name != "try" || len(st.Redirects) > 0 {
		return nil, false
	}
	if len(st.Args) < 3 || st.Args[0].Kind != ShellTokBlock {
		return nil, false
	}
	var out []ShellPipeline
	innerTok := st.Args[0]
	innerBody := innerTok.Raw[1 : len(innerTok.Raw)-1]
	innerProg := parseShellAt(innerBody, innerTok.Start+1, sp.AfterUncertainBoundary)
	if innerProg.HasHereString {
		prog.HasHereString = true
	}
	if innerProg.Uncertain {
		prog.Uncertain = true
	}
	if len(innerProg.Pipelines) > 0 {
		innerProg.Pipelines[0].Separator = sp.Separator
		out = append(out, innerProg.Pipelines...)
	}

	idx := 1
	for idx < len(st.Args) {
		kw := strings.ToLower(st.Args[idx].Value)
		if (kw == "finally" || kw == "catch") && idx+1 < len(st.Args) && st.Args[idx+1].Kind == ShellTokBlock {
			if kw == "catch" {
				prog.Uncertain = true
			}
			blk := st.Args[idx+1]
			body := blk.Raw[1 : len(blk.Raw)-1]
			subProg := parseShellAt(body, blk.Start+1, sp.AfterUncertainBoundary || prog.Uncertain)
			if subProg.HasHereString {
				prog.HasHereString = true
			}
			if subProg.Uncertain {
				prog.Uncertain = true
			}
			out = append(out, subProg.Pipelines...)
			idx += 2
			continue
		}
		// Malformed try/catch/finally clause: bail out and keep original uncertain.
		prog.Uncertain = true
		return nil, false
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

func scanHereString(cmd string, i, baseOffset int) (ShellToken, int, bool, bool) {
	if i+2 >= len(cmd) || cmd[i] != '@' || (cmd[i+1] != '\'' && cmd[i+1] != '"') {
		return ShellToken{}, i, false, false
	}
	quote := cmd[i+1]
	j := i + 2
	for j < len(cmd) && (cmd[j] == ' ' || cmd[j] == '\t') {
		j++
	}
	if j < len(cmd) && cmd[j] == '\r' {
		j++
	}
	if j >= len(cmd) || cmd[j] != '\n' {
		return ShellToken{}, i, false, false
	}
	bodyStart := j + 1
	marker := "\n" + string(quote) + "@"
	rel := strings.Index(cmd[j:], marker)
	if rel < 0 {
		return ShellToken{
			Kind:       ShellTokHereString,
			Raw:        cmd[i:],
			Value:      cmd[bodyStart:],
			Quote:      quote,
			Start:      baseOffset + i,
			End:        baseOffset + len(cmd),
			Expandable: quote == '"' && strings.ContainsAny(cmd[bodyStart:], "$\x60"),
		}, len(cmd), true, false
	}
	end := j + rel + len(marker)
	bodyEnd := j + rel
	if bodyEnd > bodyStart && cmd[bodyEnd-1] == '\r' {
		bodyEnd--
	}
	body := ""
	if bodyEnd >= bodyStart {
		body = cmd[bodyStart:bodyEnd]
	}
	return ShellToken{
		Kind:       ShellTokHereString,
		Raw:        cmd[i:end],
		Value:      body,
		Quote:      quote,
		Start:      baseOffset + i,
		End:        baseOffset + end,
		Expandable: quote == '"' && strings.ContainsAny(body, "$\x60"),
	}, end, true, true
}

func scanMergeRedirect(cmd string, i, baseOffset int) (ShellToken, int, bool) {
	if i+3 >= len(cmd) {
		return ShellToken{}, i, false
	}
	c := cmd[i]
	if !((c >= '1' && c <= '6') || c == '*') {
		return ShellToken{}, i, false
	}
	if cmd[i+1] != '>' || cmd[i+2] != '&' || cmd[i+3] < '1' || cmd[i+3] > '6' {
		return ShellToken{}, i, false
	}
	end := i + 4
	if end < len(cmd) && !isWordBreak(cmd[end]) {
		return ShellToken{}, i, false
	}
	raw := cmd[i:end]
	return ShellToken{
		Kind:  ShellTokMergeRedirect,
		Raw:   raw,
		Value: raw,
		Start: baseOffset + i,
		End:   baseOffset + end,
	}, end, true
}

func scanFileRedirect(cmd string, i, baseOffset int) (ShellToken, int, bool) {
	j := i
	if (cmd[j] >= '1' && cmd[j] <= '6' || cmd[j] == '*') && j+1 < len(cmd) && cmd[j+1] == '>' {
		j++
	}
	if cmd[j] == '>' {
		end := j + 1
		if end < len(cmd) && cmd[end] == '>' {
			end++
		}
		raw := cmd[i:end]
		return ShellToken{
			Kind:  ShellTokRedirect,
			Raw:   raw,
			Value: raw,
			Start: baseOffset + i,
			End:   baseOffset + end,
		}, end, true
	}
	if i == j && cmd[j] == '<' {
		return ShellToken{
			Kind:  ShellTokRedirect,
			Raw:   "<",
			Value: "<",
			Start: baseOffset + i,
			End:   baseOffset + i + 1,
		}, i + 1, true
	}
	return ShellToken{}, i, false
}

func scanBlock(cmd string, i, baseOffset int) (ShellToken, int, bool, bool, bool) {
	depth := 0
	var quote byte
	hasHere, hasUnc := false, false
	n := len(cmd)
	for j := i; j < n; {
		c := cmd[j]
		if quote != 0 {
			if quote == '"' && c == '`' {
				hasUnc = true
			}
			if c == quote {
				if quote == '\'' && j+1 < n && cmd[j+1] == '\'' {
					j += 2
					continue
				}
				quote = 0
			} else if c == '\r' || c == '\n' {
				hasUnc = true
			}
			j++
			continue
		}
		if _, next, ok, closed := scanHereString(cmd, j, baseOffset); ok {
			hasHere = true
			if !closed {
				hasUnc = true
			}
			j = next
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
			j++
		case '`':
			hasUnc = true
			j++
		case '#':
			hasUnc = true
			for j < n && cmd[j] != '\n' {
				j++
			}
		case '{':
			depth++
			j++
		case '}':
			depth--
			j++
			if depth == 0 {
				raw := cmd[i:j]
				return ShellToken{
					Kind:  ShellTokBlock,
					Raw:   raw,
					Value: raw,
					Start: baseOffset + i,
					End:   baseOffset + j,
				}, j, true, hasHere, hasUnc
			}
		default:
			j++
		}
	}
	raw := cmd[i:n]
	return ShellToken{
		Kind:  ShellTokBlock,
		Raw:   raw,
		Value: raw,
		Start: baseOffset + i,
		End:   baseOffset + n,
	}, n, false, hasHere, true
}

func scanQuotedToken(cmd string, i, baseOffset int) (ShellToken, int, bool, bool) {
	quote := cmd[i]
	hasBacktick := false
	var val strings.Builder
	for j := i + 1; j < len(cmd); j++ {
		c := cmd[j]
		if c == '\r' || c == '\n' {
			raw := cmd[i:j]
			return ShellToken{
				Kind:  ShellTokWord,
				Raw:   raw,
				Value: raw,
				Quote: quote,
				Start: baseOffset + i,
				End:   baseOffset + j,
			}, j, false, hasBacktick
		}
		if quote == '"' && c == '`' {
			hasBacktick = true
		}
		if c == quote {
			if quote == '\'' && j+1 < len(cmd) && cmd[j+1] == '\'' {
				val.WriteByte('\'')
				j++
				continue
			}
			raw := cmd[i : j+1]
			return ShellToken{
				Kind:  ShellTokWord,
				Raw:   raw,
				Value: val.String(),
				Quote: quote,
				Start: baseOffset + i,
				End:   baseOffset + j + 1,
			}, j + 1, true, hasBacktick
		}
		val.WriteByte(c)
	}
	raw := cmd[i:]
	return ShellToken{
		Kind:  ShellTokWord,
		Raw:   raw,
		Value: raw,
		Quote: quote,
		Start: baseOffset + i,
		End:   baseOffset + len(cmd),
	}, len(cmd), false, hasBacktick
}

func scanWordToken(cmd string, i, baseOffset int) (ShellToken, int, bool, bool, bool) {
	n := len(cmd)
	j := i
	hasHere, uncertain, hasBacktick := false, false, false
	for j < n {
		c := cmd[j]
		if isWordBreak(c) {
			break
		}
		if c == '`' {
			hasBacktick = true
			uncertain = true
			j++
			continue
		}
		if _, next, ok, closed := scanHereString(cmd, j, baseOffset); ok {
			hasHere = true
			if !closed {
				uncertain = true
			}
			j = next
			continue
		}
		if c == '\'' || c == '"' {
			_, next, closed, bt := scanQuotedToken(cmd, j, baseOffset)
			if !closed {
				uncertain = true
			}
			if bt {
				hasBacktick = true
				uncertain = true
			}
			j = next
			continue
		}
		j++
	}
	raw := cmd[i:j]
	return ShellToken{
		Kind:  ShellTokWord,
		Raw:   raw,
		Value: raw,
		Start: baseOffset + i,
		End:   baseOffset + j,
	}, j, hasHere, uncertain, hasBacktick
}

func isWordBreak(c byte) bool {
	switch c {
	case ' ', '\t', '\r', '\n', ';', '|', '&', '<', '>':
		return true
	}
	return false
}

// ParseDirCommand parses directory-stack commands (Set-Location/cd/chdir/sl,
// Push-Location/pushd, Pop-Location/popd) including PowerShell common flags
// (-Path, -LiteralPath, --, -ErrorAction/-EA, -PassThru) in any argument order.
func ParseDirCommand(stage ShellCommand) (kind, target string, errorStop, ok bool) {
	if stage.AssignVar != "" || stage.CallOp || len(stage.Redirects) > 0 {
		return "", "", false, false
	}
	switch stage.Name {
	case "set-location", "cd", "chdir", "sl":
		kind = "cd"
	case "push-location", "pushd":
		kind = "push"
	case "pop-location", "popd":
		kind = "pop"
	default:
		return "", "", false, false
	}
	afterEndOfOpts := false
	for i := 0; i < len(stage.Args); i++ {
		tok := stage.Args[i]
		if tok.Kind != ShellTokWord {
			return kind, "", false, false
		}
		if !afterEndOfOpts && tok.Quote == 0 && strings.HasPrefix(tok.Raw, "-") {
			lower := strings.ToLower(tok.Raw)
			if lower == "--" {
				if kind == "pop" {
					return kind, "", false, false
				}
				afterEndOfOpts = true
				continue
			}
			if lower == "-passthru" {
				continue
			}
			if lower == "-erroraction" || lower == "-ea" {
				if i+1 >= len(stage.Args) || stage.Args[i+1].Kind != ShellTokWord {
					return kind, "", false, false
				}
				val := stage.Args[i+1]
				if val.Quote == 0 && strings.HasPrefix(val.Raw, "-") {
					return kind, "", false, false
				}
				if strings.EqualFold(val.Value, "stop") {
					errorStop = true
				}
				i++
				continue
			}
			if param, attached, hasColon := strings.Cut(lower, ":"); hasColon && (param == "-erroraction" || param == "-ea") {
				val := strings.Trim(attached, "'\"")
				if val == "" {
					return kind, "", false, false
				}
				if strings.EqualFold(val, "stop") {
					errorStop = true
				}
				continue
			}
			if kind != "pop" && (lower == "-path" || lower == "-literalpath") {
				if i+1 >= len(stage.Args) || stage.Args[i+1].Kind != ShellTokWord || target != "" {
					return kind, "", false, false
				}
				next := stage.Args[i+1]
				if next.Quote == 0 && strings.HasPrefix(next.Raw, "-") {
					return kind, "", false, false
				}
				target = next.Value
				i++
				continue
			}
			return kind, "", false, false
		}
		if kind == "pop" || target != "" {
			return kind, "", false, false
		}
		target = tok.Value
	}
	if kind == "pop" {
		return kind, "", errorStop, true
	}
	if target == "" || strings.HasPrefix(target, "-") || strings.HasPrefix(strings.ToLower(target), "file:") ||
		strings.ContainsAny(target, "$%~*?[]:|&;<>\n\r\x60") {
		return kind, "", false, false
	}
	target = strings.ReplaceAll(target, `\`, "/")
	if strings.HasPrefix(target, "/") {
		return kind, "", false, false
	}
	return kind, target, errorStop, true
}
