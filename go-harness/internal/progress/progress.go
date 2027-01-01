// Package progress detects repeated tool observations across model calls.
// Engines supply completed, ordered results and attach warnings to requests only.
package progress

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

type State struct {
	RequestKey      string   `json:"requestKey,omitempty"`
	CommandKey      string   `json:"commandKey,omitempty"`
	CommandCount    int      `json:"commandCount,omitempty"`
	RepeatRequested bool     `json:"repeatRequested,omitempty"`
	Last            string   `json:"last"`
	Recent          []string `json:"recent"`
	Failures        []bool   `json:"failures,omitempty"`
	Warning         string   `json:"warning"`
	Warned          bool     `json:"warned"`
}

type Stalled struct{}

func (*Stalled) Unwrap() error { return harness.ErrNoProgress }

func (*Stalled) Error() string {
	return "Agent stopped without completing the task: repeated tool calls produced identical observations despite a change-strategy warning. Inspect the results and send a new instruction to continue; no side effects were automatically retried."
}

func (s *State) Request(text string) {
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(text)))
	// After compaction the last observation may have disappeared even
	// though this is still the same instruction.
	if key != s.RequestKey {
		if s.CommandCount > 0 {
			s.Warning, s.Warned = "", false
		}
		s.CommandKey, s.CommandCount = "", 0
		s.RequestKey = key
	}
	s.RepeatRequested = explicitRepetition.MatchString(text)
}

func (s *State) Observe(id, name, arguments, content string, known, failed bool) {
	s.Last = id
	if known && !failed && !s.RepeatRequested && guardCompletedCommand(s, name, content, arguments) {
		return
	}
	s.CommandKey, s.CommandCount = "", 0
	if name == "task_wait" || name == "task_status" {
		s.Recent, s.Failures, s.Warning, s.Warned = nil, nil, "", false
		return
	}
	// Successful mutations/commands may change state despite returning "OK".
	eligible := failed
	switch name {
	case "read_file", "search_files", "web_search", "web_fetch", "glob", "grep", "ls", "list_directory", "history_search":
		eligible = true
	}
	if !eligible || !known {
		s.Recent = nil
		s.Failures = nil
		s.Warning = ""
		s.Warned = false
		return
	}
	b, _ := json.Marshal([]string{name, arguments, stableObservation(content)})
	s.Recent = append(s.Recent, fmt.Sprintf("%x", sha256.Sum256(b)))
	s.Failures = append(s.Failures, failed)
	if len(s.Recent) > 20 {
		s.Recent = s.Recent[len(s.Recent)-20:]
	}
	if len(s.Failures) > 20 {
		s.Failures = s.Failures[len(s.Failures)-20:]
	}
	if RepeatedCycles(s.Recent) >= 3 {
		s.Warning = "Progress warning: the same tool calls and observations are repeating without new evidence. Assess whether another attempt is useful, change the approach, ask for necessary information, or clearly explain the blocker. Inspect possible partial effects before repeating a mutation."
		s.Warning += " Continued identical observations will stop this run as incomplete."
	} else {
		s.Warning = ""
		s.Warned = false
	}
}

// Successful commands can have effects even if their output is unchanged.
// Use a separate, more conservative threshold, and never retry on a stop.
const CommandWarn = 5
const CommandStop = 12

var explicitRepetition = regexp.MustCompile(`(?i)(?:重复执行|循环执行|轮询|持续监[测控]|每隔|(?:执行|运行|重复|连续)[^，。\n]{0,12}[0-9一二三四五六七八九十百]+\s*次|\b(?:poll(?:ing)?|repeat(?:edly)?|every \d+|\d+ times)\b)`)

func CommandFingerprint(content string) string {
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(content), &fields) == nil && fields["stdout"] != nil && fields["exitCode"] != nil {
		for _, key := range []string{"id", "pid", "resourceId", "startedAt", "finishedAt", "durationMs"} {
			delete(fields, key)
		}
		b, _ := json.Marshal(fields)
		return fmt.Sprintf("%x", sha256.Sum256(b))
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(content)))
}

func guardCompletedCommand(s *State, name, content, arguments string) bool {
	switch name {
	case "execute", "bash":
	case "edit_file", "write_file", "str_replace":
		// Never interpret an opaque OK as a version comparison.
		var v struct {
			Version string `json:"version"`
		}
		if json.Unmarshal([]byte(content), &v) != nil || v.Version == "" {
			return false
		}
	default:
		return false
	}
	result := CommandFingerprint(content)
	if strings.HasPrefix(content, "[Tool output:") {
		header, _, _ := strings.Cut(content, "\n")
		_, key, ok := strings.Cut(header, "; commandDigest=")
		if !ok || len(key) != 65 || key[64] != ']' {
			return false
		}
		result = key[:64]
	}
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(name+"\x00"+arguments+"\x00"+result)))
	s.Recent, s.Failures = nil, nil
	if s.CommandKey != key {
		s.CommandKey, s.CommandCount = key, 0
		s.Warning, s.Warned = "", false
	}
	s.CommandCount++
	if s.CommandCount >= CommandWarn {
		s.Warning = "Progress warning: identical successful commands or versioned edits keep returning the same result. Check actual state and change strategy. Do not repeat side effects. Continued repetition will stop this run."
	}
	return true
}

// Identical successful observations stop after five cycles. Identical failures
// get more room for deliberate recovery (for example waiting for a service),
// but an unchanged failing call can no longer loop without bound.
const (
	StopCycles       = 5
	FailedStopCycles = 8
)

func ShouldStop(s State) bool {
	if !s.Warned {
		return false
	}
	if s.CommandCount >= CommandStop {
		return true
	}
	cycles := RepeatedCycles(s.Recent)
	if hasRecoveryObservations(s) {
		return cycles >= FailedStopCycles
	}
	return cycles >= StopCycles
}

// FailedObservation recognizes host-written failure text, including a
// failure whose oversized text was replaced by a snapshot marker and preview.
// Tool content that merely mentions the phrase is not a failure.
func FailedObservation(content string) bool {
	if strings.HasPrefix(content, "[Tool output:") {
		_, content, _ = strings.Cut(content, "\n")
	}
	return strings.HasPrefix(content, "Tool failed:") || strings.HasPrefix(content, "Tool permission denied;")
}

// Snapshot references are random per stored output. Remove them so repeated
// identical oversized observations still compare equal; the byte count and
// preview remain part of the observation.
var toolOutputSnapshotID = regexp.MustCompile(`session snapshot "[^"]*"|id="[^"]*"`)

func stableObservation(content string) string {
	if !strings.HasPrefix(content, "[Tool output:") {
		return content
	}
	line, rest, _ := strings.Cut(content, "\n")
	return toolOutputSnapshotID.ReplaceAllString(line, "") + "\n" + rest
}

func hasRecoveryObservations(s State) bool {
	for _, failed := range s.Failures {
		if failed {
			return true
		}
	}
	return false
}

func RepeatedCycles(values []string) int {
	best := 0
	for width := 1; width <= 4 && width <= len(values); width++ {
		count := 1
		for end := len(values) - width; end >= width; end -= width {
			equal := true
			for j := 0; j < width; j++ {
				if values[end-width+j] != values[len(values)-width+j] {
					equal = false
					break
				}
			}
			if !equal {
				break
			}
			count++
		}
		if count > best {
			best = count
		}
	}
	return best
}
