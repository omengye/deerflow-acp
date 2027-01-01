package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/hosttool"
	"github.com/omengye/deerflow-acp/go-harness/internal/toolargs"
	"github.com/omengye/deerflow-acp/go-harness/internal/toolidentity"
)

type builtin[T, D any] struct {
	toolidentity.Native
	spec   *hosttool.Spec
	invoke func(context.Context, T) (D, error)
}

func (t *builtin[T, D]) Info(context.Context) (*hosttool.Spec, error) { return t.spec, nil }

func (t *builtin[T, D]) Run(ctx context.Context, raw string) (string, error) {
	if _, ok := toolargs.Object([]byte(raw)); !ok {
		return "", harness.MarkToolNotExecuted(errors.New("tool input must be exactly one JSON object"))
	}
	var in T
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&in); err != nil {
		return "", harness.MarkToolNotExecuted(err)
	}
	result, err := t.invoke(ctx, in)
	if err != nil {
		// Only these host-owned readers can attest that a failure had no effect.
		switch t.spec.Name {
		case "ls", "list_directory", "search_files", "read_file", "glob", "grep", "read_tool_output", "read_attachment", "analyze_attachment", "list_attachments", "search_memory", "get_memory_state", "web_search", "web_fetch", "image_search":
			err = harness.MarkToolNoEffect(err)
		}
		return "", err
	}
	if text, ok := any(result).(string); ok {
		return text, nil
	}
	out, err := json.Marshal(result)
	return string(out), err
}

func inferTool[T, D any](name, description string, invoke func(context.Context, T) (D, error)) (hosttool.TextTool, error) {
	spec, err := hosttool.Describe[T](name, description)
	if err != nil {
		return nil, err
	}
	return &builtin[T, D]{Native: toolidentity.Builtin(name), spec: spec, invoke: invoke}, nil
}
