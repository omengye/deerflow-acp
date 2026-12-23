package harness

import (
	"encoding/json"
	"path"
	"regexp"
	"strconv"
	"strings"
)

// text is for shell rules and document discovery. Keep the original vector
// as well: a single argument containing "status --short" is not two flags.
type permissionCommand struct {
	text, executable, shortName string
	args                        []string
	restrictionText             string
}

func (c *permissionCommand) decodeArgv(fields map[string]json.RawMessage) bool {
	if json.Unmarshal(fields["executable"], &c.executable) != nil || strings.TrimSpace(c.executable) == "" {
		return false
	}
	if raw := fields["args"]; raw != nil {
		var values []json.RawMessage
		if json.Unmarshal(raw, &values) != nil || values == nil || len(values) > 1024 {
			return false
		}
		for _, value := range values {
			var arg string
			if len(value) == 0 || value[0] != '"' || json.Unmarshal(value, &arg) != nil {
				return false
			}
			c.args = append(c.args, arg)
		}
	}
	if strings.ContainsRune(c.executable, 0) {
		return false
	}
	var b strings.Builder
	for _, word := range c.args {
		if strings.ContainsRune(word, 0) {
			return false
		}
		b.WriteByte(' ')
		b.WriteString(ruleWord(word))
	}
	c.text = ruleWord(c.executable) + b.String()
	c.shortName = strings.TrimSuffix(strings.ToLower(path.Base(strings.ReplaceAll(c.executable, "\\", "/"))), ".exe")
	// Also enforce a restriction on "git status" when the backend requires
	// the absolute path to git.exe. Never expand the scope of an allow rule.
	if c.shortName != c.executable {
		c.restrictionText = ruleWord(c.shortName) + b.String()
	}
	return true
}

func ruleWord(word string) string {
	if word == "" || strings.ContainsAny(word, " \t\r\n\"'") {
		return strconv.Quote(word)
	}
	return word
}

var simpleArg = regexp.MustCompile(`^[a-zA-Z0-9_./@+-]+$`)

// The backend separately requires a pinned executable allowlist. Do not
// infer safety for unknown programs, interpreters or options carrying code.
// Check the operands, not the location of the already approved executable.
func (c permissionCommand) ordinaryArgv() bool {
	file := strings.ReplaceAll(c.executable, "\\", "/")
	name := c.shortName
	if strings.ContainsAny(file, "\r\n\t\"';&|$%\x60<>") || sensitiveResource.MatchString(file) ||
		strings.Contains(file, "../") || strings.HasPrefix(file, "//") ||
		strings.Contains(file, "/") && !strings.HasPrefix(file, "/") && !(len(file) > 3 && file[1:3] == ":/") {
		return false
	}
	for _, arg := range c.args {
		if !simpleArg.MatchString(arg) || strings.HasPrefix(arg, "/") || strings.Contains(arg, "..") && arg != "./..." {
			return false
		}
	}
	if riskyCommand(name + " " + strings.Join(c.args, " ")) {
		return false
	}
	args := c.args
	switch name {
	case "pwd":
		return len(args) == 0
	case "echo", "ls", "cat":
		return true
	case "git":
		if len(args) == 0 {
			return false
		}
		switch args[0] {
		case "status", "diff", "log", "show", "version", "--version":
			for _, arg := range args[1:] {
				if strings.HasPrefix(arg, "-") {
					switch arg {
					case "--", "--short", "--branch", "-s", "-sb", "--porcelain", "--stat", "--name-only", "--cached", "--staged", "--oneline", "-1":
					default:
						return false
					}
				}
			}
			return true
		}
	case "go":
		if len(args) == 1 && args[0] == "version" {
			return true
		}
		if len(args) > 0 && (args[0] == "test" || args[0] == "build" || args[0] == "list") {
			for _, arg := range args[1:] {
				if strings.HasPrefix(arg, "-") && arg != "-v" {
					return false
				}
			}
			return true
		}
	}
	return false
}
