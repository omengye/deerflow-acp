package hosttools

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

const maxCommandExcerptInput = 4 << 20

// Identify output shapes, never parse or rewrite the shell command. Keep
// separate quotas so long git listings cannot displace a failure in stderr.
var diagnosticLine = regexp.MustCompile(`(?i)^(?:--- FAIL:|FAIL[ \t]|panic:|fatal(?: error)?:|error(?:\[[^\]]+\])?:|thread .{0,180} panicked|assertion .*failed|#\d+ ERROR:|failed to solve:|--> |.{1,200}\.(?:go|rs):[0-9]+:|test .{1,220} \.\.\. FAILED)`)
var summaryLine = regexp.MustCompile(`(?i)^(?:test result:|failures:|[0-9]+ files? changed|successfully (?:built|tagged)|#\d+ (?:writing image|naming to|exporting manifest)|[0-9]+ passed|ok[ \t]+[^ ]+\s+[0-9.]+s$)`)
var gitLine = regexp.MustCompile(`^(?:diff --git |(?:modified|deleted|new file|renamed):\s+|(?:[MTADRCU?][MTADRCU? ]| [MTADRCU?]) .+|.{1,200} \|\s+[0-9]+ [+-]+)`)

func trimUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

func commandExcerpt(output string, budget int) string {
	if len(output) > maxCommandExcerptInput || budget < 512 {
		return ""
	}
	body := output
	if strings.HasPrefix(body, "Tool failed:") {
		_, body, _ = strings.Cut(body, "\nTool output: ")
		if body == "" {
			return ""
		}
	}
	var command harness.CommandSnapshot
	if json.Unmarshal([]byte(body), &command) != nil || command.State == "" || command.ExitCode == nil {
		return ""
	}
	var diagnostic, summary, files, repeated strings.Builder
	put := func(b *strings.Builder, limit int, name string, num int, line string) {
		if b.Len() >= limit {
			return
		}
		txt := fmt.Sprintf("%s:%d %s\n", name, num, trimUTF8(line, min(256, limit-b.Len())))
		if len(txt)+b.Len() <= limit {
			b.WriteString(txt)
		}
	}
	scan := func(name, stream string) {
		n, same, follow := 0, 0, 0
		prev := ""
		flush := func() {
			if same >= 4 && prev != "" {
				put(&repeated, budget/5, name, n-same+1, fmt.Sprintf("(x%d) %s", same, prev))
			}
		}
		for line := range strings.SplitSeq(stream, "\n") {
			line = strings.TrimSuffix(line, "\r")
			if n > 0 && line == prev {
				n++
				same++
				continue
			}
			flush()
			prev, same = line, 1
			n++
			if len(line) > 4096 {
				line = trimUTF8(line, 4096)
			}
			value := strings.TrimSpace(line)
			switch {
			case diagnosticLine.MatchString(value):
				put(&diagnostic, budget/2, name, n, value)
				follow = 1
			case summaryLine.MatchString(value):
				put(&summary, budget/4, name, n, value)
			case gitLine.MatchString(line):
				put(&files, budget/4, name, n, value)
			case follow > 0 && value != "":
				put(&diagnostic, budget/2, name, n, value)
				follow--
			}
		}
		flush()
	}
	scan("stderr", command.Stderr.Text)
	scan("stdout", command.Stdout.Text)
	if diagnostic.Len()+summary.Len()+files.Len()+repeated.Len() == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[Partial command excerpts, exit=%d, stdoutTruncated=%t, stderrTruncated=%t. Line numbers refer to captured streams.]\n", *command.ExitCode, command.Stdout.Truncated, command.Stderr.Truncated)
	for _, section := range []string{diagnostic.String(), summary.String(), files.String(), repeated.String()} {
		if b.Len()+len(section) <= budget {
			b.WriteString(section)
		}
	}
	return b.String()
}
