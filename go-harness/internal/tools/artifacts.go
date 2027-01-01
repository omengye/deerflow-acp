package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/hosttool"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
	"github.com/omengye/deerflow-acp/go-harness/internal/toolidentity"
)

type artifactInput struct {
	Paths []string `json:"paths" jsonschema:"required,description=One to sixteen paths inside .deerflow/outputs in the selected workspace"`
}

type artifactTool struct {
	toolidentity.Native
	info  *hosttool.Spec
	stage func(context.Context, string, []string) ([]harness.Content, error)
}

// PresentFilesTool stages immutable output snapshots. The runtime commits the
// staged assets together with the terminal tool event and receipt before any
// reference is delivered to ACP. Stage itself must not publish client events.
func PresentFilesTool(stage func(context.Context, string, []string) ([]harness.Content, error), maxArtifactBytes int64) (hosttool.TextTool, error) {
	if stage == nil {
		return nil, errors.New("artifact staging backend is required")
	}
	info, err := hosttool.Describe[artifactInput]("present_files", fmt.Sprintf("Present completed output files to the user. Each file must be a regular file at most %d bytes (%.2f MiB). First create files inside .deerflow/outputs in the selected workspace, then provide their paths. This snapshots existing files and records stable artifact references. In a connected chat, supported channels upload these snapshots as reply attachments. Publish only requested deliverables. To resend a file, call this tool again instead of copying a previous link. Success confirms local publication only. /mnt/user-data/outputs/... is an alias for that directory.", maxArtifactBytes, float64(maxArtifactBytes)/(1024*1024)))
	if err != nil {
		return nil, err
	}
	return &artifactTool{Native: toolidentity.Builtin("present_files"), info: info, stage: stage}, nil
}

func (t *artifactTool) Info(context.Context) (*hosttool.Spec, error) { return t.info, nil }
func (t *artifactTool) Run(ctx context.Context, args string) (string, error) {
	paths, ok := harness.PresentationPaths(json.RawMessage(args))
	if !ok {
		return "", harness.ErrInvalidInput
	}
	callID := interaction.ToolCallID(ctx, nil)
	if callID == "" {
		return "", errors.New("artifact publication requires an active tool call")
	}
	content, err := t.stage(ctx, callID, paths)
	if err != nil {
		return "", err
	}
	data, err := json.Marshal(struct {
		Artifacts []harness.Content `json:"artifacts"`
	}{content})
	return string(data), err
}
