package skills

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/omengye/deerflow-acp/go-harness/internal/hosttool"
	"github.com/omengye/deerflow-acp/go-harness/internal/toolidentity"
)

func (s *Snapshot) ReadFileTool() hosttool.TextTool {
	return &readFileTool{Native: toolidentity.Builtin("read_skill_file"), snapshot: s}
}

type readFileTool struct {
	toolidentity.Native
	snapshot *Snapshot
}

// SkillSnapshot exposes the same immutable, role-scoped source to engine
// adapters. Its lifetime remains owned by the extension that issued this tool.
func (t *readFileTool) SkillSnapshot() *Snapshot { return t.snapshot }

func (t *readFileTool) Info(context.Context) (*hosttool.Spec, error) {
	return &hosttool.Spec{
		Name: "read_skill_file", Description: "Read a UTF-8 support file from an authorized immutable skill snapshot. Use the skill name and a relative path such as references/guide.md. skill:// references are virtual; they cannot be opened with workspace or shell tools. This tool never writes or executes files.",
		InputSchema: &jsonschema.Schema{Type: "object", Required: []string{"skill", "path"}, Properties: map[string]*jsonschema.Schema{"skill": {Type: "string", Description: "Enabled skill name in this run's snapshot"}, "path": {Type: "string", Description: "File path relative to that skill; no absolute paths, parent traversal or URLs"}}},
	}, nil
}
func (t *readFileTool) Run(ctx context.Context, args string) (string, error) {
	if len(args) > 4096 {
		return "", invalid("read_skill_file arguments exceed limit")
	}
	var in struct {
		Skill string `json:"skill"`
		Path  string `json:"path"`
	}
	d := json.NewDecoder(strings.NewReader(args))
	d.DisallowUnknownFields()
	if err := d.Decode(&in); err != nil {
		return "", invalid("read_skill_file arguments are invalid")
	}
	var extra any
	if err := d.Decode(&extra); !errors.Is(err, io.EOF) {
		return "", invalid("read_skill_file requires one JSON object")
	}
	data, err := t.snapshot.ReadFile(ctx, in.Skill, in.Path)
	if err != nil {
		return "", err
	}
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return "", invalid("binary skill files cannot be rendered as text")
	}
	if err = t.snapshot.observeRead(ctx, in.Skill, in.Path, "support_read"); err != nil {
		return "", err
	}
	return string(data), nil
}
