package harness

import (
	"regexp"
	"strings"
)

// Narrow exceptions to the protected-directory rule. Only consume entire
// statements: treating a path assignment in isolation as harmless could hide
// a later write through the variable. No shell or filesystem access here.
const (
	installPath    = `[a-z]:[\\/]program files(?: \(x86\))?(?:[\\/][a-z0-9_. ()+-]+)+`
	installLiteral = `(?:'` + installPath + `'|"` + installPath + `")`
	psName         = `\$[a-z_][a-z0-9_]*`
)

var (
	installAssignment = regexp.MustCompile(`(?i)^(` + psName + `)\s*=\s*` + installLiteral + `$`)
	installRead       = regexp.MustCompile(`(?i)^(?:` + psName + `\s*=\s*)?(?:get-item|test-path|resolve-path|get-authenticodesignature)\s+(?:-literalpath\s+)?(?:` + installLiteral + `|(` + psName + `))(?:\s+-force)?$`)
)

// Only relax the installation path check for a complete sequence of metadata
// reads. Track literal local variables, never resolve variables from the shell.
func installationProbe(cmd string) bool {
	if len(cmd) > 8192 || strings.ContainsAny(cmd, "\x00\x60") || strings.Contains(cmd, "..") || sensitiveResource.MatchString(cmd) {
		return false
	}
	cmd = strings.ReplaceAll(cmd, "\r\n", "\n")
	if strings.ContainsRune(cmd, '\r') {
		return false
	}
	for _, rule := range riskCommands {
		if rule.MatchString(cmd) {
			return false
		}
	}
	// Neither separator can occur in a supported literal.
	lines := strings.FieldsFunc(cmd, func(r rune) bool { return r == '\n' || r == ';' })
	var target string
	reads := 0
	for _, line := range lines {
		line = strings.Trim(line, " \t")
		if line == "" {
			continue
		}
		if set := installAssignment.FindStringSubmatch(line); set != nil && target == "" && reads == 0 {
			target = set[1]
			continue
		}
		read := installRead.FindStringSubmatch(line)
		if read == nil || !strings.EqualFold(target, read[1]) {
			return false
		}
		reads++
	}
	return reads != 0
}
