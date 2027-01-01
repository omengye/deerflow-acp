package tools

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/hosttool"
	"github.com/omengye/deerflow-acp/go-harness/internal/toolargs"
)

// HashlineMode is captured with the tool contract for the whole run. Its
// zero value preserves the original exact-only contract on old checkpoints.
type HashlineMode string

const (
	HashlineOff  HashlineMode = ""
	HashlineCode HashlineMode = "code"
	HashlineAll  HashlineMode = "all"
)

func WorkspaceHashline(req harness.RunRequest, policy harness.ToolPolicy, configured []harness.BuiltinToolConfig) HashlineMode {
	allows := func(name string) bool {
		return policy.Allows(name) && (req.RoleTools == nil || req.RoleTools.Allows(name))
	}
	if req.Session.Mode == "plan" || req.Session.IsReadOnly() || !allows("read_file") {
		return HashlineOff
	}
	canEdit := allows("edit_file")
	for _, t := range configured {
		if t.Name == "str_replace" && allows(t.Name) {
			canEdit = true
		}
	}
	if !canEdit {
		return HashlineOff
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("DEERFLOW_HASHLINE"))) {
	case "", "auto", "code":
		return HashlineCode
	case "1", "true", "on":
		return HashlineAll
	default:
		return HashlineOff
	}
}

// Classify the opened file, not the wording of the user's prompt. A mixed
// workspace can contain source, documents and very large logs.
func (mode HashlineMode) supports(path string) bool {
	if mode != HashlineCode {
		return mode == HashlineAll
	}
	name := strings.ToLower(filepath.Base(path))
	switch name {
	case "makefile", "dockerfile", "containerfile", "jenkinsfile", "gemfile", "rakefile",
		"go.mod", "go.work", "cargo.toml", "package.json", "tsconfig.json", "pyproject.toml", "cmakelists.txt":
		return true
	}
	switch filepath.Ext(name) {
	case ".go", ".rs", ".py", ".pyi", ".js", ".jsx", ".ts", ".tsx", ".mjs", ".cjs", ".mts", ".cts", ".vue", ".svelte",
		".java", ".kt", ".kts", ".swift", ".c", ".cc", ".cpp", ".h", ".hpp", ".cs", ".m", ".mm", ".scala", ".dart",
		".html", ".htm", ".css", ".scss", ".less", ".sql", ".lua", ".rb", ".php", ".pl", ".r", ".sh", ".bash",
		".zsh", ".fish", ".ps1", ".psm1", ".cmd", ".bat", ".proto", ".gradle", ".cmake", ".tf", ".zig", ".ex", ".exs":
		return true
	}
	return false
}

func (mode HashlineMode) anchors(path, content string, start, end int) []string {
	if !mode.supports(path) || len(content) > maxFileBytes {
		return nil
	}
	return lineAnchors(content, start, end)
}

type lineEdit struct {
	Start string  `json:"start"`
	End   string  `json:"end,omitempty"`
	Text  *string `json:"text"`
}

func (e *lineEdit) UnmarshalJSON(raw []byte) error {
	fields, ok := toolargs.Object(raw)
	if !ok {
		return errors.New("ambiguous line edit")
	}
	for k, v := range fields {
		if (k != "start" && k != "end" && k != "text") || string(v) == "null" {
			return errors.New("invalid line edit field")
		}
	}
	type plain lineEdit
	return json.Unmarshal(raw, (*plain)(e))
}

type anchoredEdit struct {
	Path            string     `json:"path"`
	ExpectedVersion string     `json:"expected_version"`
	Old             *string    `json:"old_text,omitempty"`
	New             *string    `json:"new_text,omitempty"`
	Edits           []lineEdit `json:"edits,omitempty"`
}
type anchoredReplace struct {
	Description     string     `json:"description,omitempty"`
	Path            string     `json:"path"`
	ExpectedVersion string     `json:"expected_version"`
	Old             *string    `json:"old_str,omitempty"`
	New             *string    `json:"new_str,omitempty"`
	All             bool       `json:"replace_all,omitempty"`
	Edits           []lineEdit `json:"edits,omitempty"`
}

func lineAnchor(number int, line string) string {
	hash := sha256.Sum256([]byte(strconv.Itoa(number) + "\x00" + line))
	return fmt.Sprintf("%d#%x", number, hash[:6])
}

// Do not issue anchors for partial lines or expose masked credential text.
func lineAnchors(content string, start, end int) []string {
	if start >= end || start < 0 || end > len(content) || start > 0 && content[start-1] != '\n' {
		return nil
	}
	line := 1 + strings.Count(content[:start], "\n")
	var anchors []string
	for start < end && len(anchors) < 400 {
		stop := end
		if i := strings.IndexByte(content[start:end], '\n'); i >= 0 {
			stop = start + i + 1
		} else if end < len(content) {
			break
		}
		anchors = append(anchors, lineAnchor(line, content[start:stop]))
		start = stop
		line++
	}
	return anchors
}
func replaceLines(ctx context.Context, original string, edits []lineEdit) (string, error) {
	if len(edits) == 0 || len(edits) > 64 || !utf8.ValidString(original) {
		return "", errors.New("expected 1 to 64 edits on UTF-8 text")
	}
	lines := strings.SplitAfter(original, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	lookup := func(ref string) (int, error) {
		n, _, ok := strings.Cut(ref, "#")
		index, err := strconv.Atoi(n)
		if !ok || err != nil || index < 1 || index > len(lines) || ref != lineAnchor(index, lines[index-1]) {
			return 0, errors.New("stale or invalid line anchor; read_file again")
		}
		return index - 1, nil
	}
	type change struct {
		start, end int
		text       string
	}
	var batch []change
	for _, edit := range edits {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		start, err := lookup(edit.Start)
		if err != nil {
			return "", err
		}
		end := start
		if edit.End != "" {
			end, err = lookup(edit.End)
			if err != nil {
				return "", err
			}
		}
		if end < start || edit.Text == nil || !utf8.ValidString(*edit.Text) || strings.ContainsRune(*edit.Text, 0) {
			return "", errors.New("invalid anchored replacement")
		}
		text := strings.ReplaceAll(*edit.Text, "\r\n", "\n")
		if strings.ContainsRune(text, '\r') {
			return "", errors.New("unexpected carriage return")
		}
		ending := "\n"
		if strings.HasSuffix(lines[start], "\r\n") {
			ending = "\r\n"
		}
		if text != "" {
			if strings.HasSuffix(lines[end], "\n") && !strings.HasSuffix(text, "\n") {
				text += "\n"
			}
			text = strings.ReplaceAll(text, "\n", ending)
		}
		old := strings.Join(lines[start:end+1], "")
		text, err = restoreSecretMarkersInFile(ctx, text, old)
		if err != nil {
			return "", err
		}
		batch = append(batch, change{start, end, text})
	}
	sort.Slice(batch, func(i, j int) bool { return batch[i].start < batch[j].start })
	next := 0
	var out strings.Builder
	for _, change := range batch {
		if change.start < next {
			return "", errors.New("overlapping line edits")
		}
		for _, line := range lines[next:change.start] {
			out.WriteString(line)
		}
		out.WriteString(change.text)
		next = change.end + 1
	}
	for _, line := range lines[next:] {
		out.WriteString(line)
	}
	return out.String(), nil
}

func hashlineTool(paths workspacePaths, migrated bool, exact hosttool.TextTool) (hosttool.TextTool, error) {
	const desc = " Supply either the exact old/new pair or edits with inclusive start and optional end anchors from read_file. Each text replaces whole lines, empty deletes. Supply the full expected_version. All edits use the same original file."
	apply := func(ctx context.Context, in anchoredEdit, all bool) (string, error) {
		if in.Edits == nil {
			if in.Old == nil || in.New == nil {
				return "", harness.MarkToolNotExecuted(errors.New("both exact strings are required"))
			}
			var v any = editInput{Path: in.Path, OldText: *in.Old, NewText: *in.New, ExpectedVersion: in.ExpectedVersion}
			if migrated {
				v = migratedReplace{migratedPath: migratedPath{Path: in.Path}, OldStr: *in.Old, NewStr: *in.New, ReplaceAll: all, ExpectedVersion: in.ExpectedVersion}
			}
			raw, err := json.Marshal(v)
			if err != nil {
				return "", err
			}
			return exact.Run(ctx, string(raw))
		}
		if in.Old != nil || in.New != nil || all || len(in.ExpectedVersion) != 64 {
			return "", harness.MarkToolNotExecuted(errors.New("line edits require a file version and cannot mix with exact replacement"))
		}
		root, p, done, err := paths.document(ctx, in.Path, migrated, true)
		if err != nil {
			return "", err
		}
		defer done()
		if !paths.hashline.supports(p) {
			return "", harness.MarkToolNotExecuted(errors.New("use exact replacement for files without line anchors"))
		}
		return mutateVersionedFile(ctx, root, p, in.ExpectedVersion, func(original string, exists bool) (string, error) {
			if !exists {
				return "", errors.New("missing file")
			}
			return replaceLines(ctx, original, in.Edits)
		})
	}
	if migrated {
		return inferTool("str_replace", "Replace old_str with new_str. Without replace_all, match once."+desc, func(ctx context.Context, in anchoredReplace) (string, error) {
			return apply(ctx, anchoredEdit{in.Path, in.ExpectedVersion, in.Old, in.New, in.Edits}, in.All)
		})
	}
	return inferTool("edit_file", "Replace one occurrence of old_text with new_text."+desc, func(ctx context.Context, in anchoredEdit) (string, error) { return apply(ctx, in, false) })
}
