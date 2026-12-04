package harness

import (
	"context"
	"errors"
	"slices"
)

var ErrModelAudioUnavailable = errors.New("selected model does not support audio input")

const (
	DefaultMaxArtifactSizeMiB int64 = 500
	MaxInputImageBytes        int64 = 20 * 1024 * 1024
	MaxInputImagesPerTurn           = 8
	MaxInputImageTotalBytes   int64 = 40 * 1024 * 1024
	MaxInputFileBytes         int64 = 25 * 1024 * 1024
	MaxTextAttachmentBytes          = 1024 * 1024
	MaxTextAttachments              = 8
	MaxTextAttachmentTotal          = 4 * 1024 * 1024
	MaxInputAudioBytes        int64 = 20 << 20
	MaxInputAudioTotalBytes   int64 = 40 << 20
	MaxInputAudioClips              = 8
	AssetAudio                      = "audio"
	AssetImage                      = "image"
	AssetFile                       = "file"
	AssetArtifact                   = "artifact"
	AssetToolOutput                 = "tool_output"
)

// AssetRef is durable metadata, never image bytes or a provider download URL.
// Resolving it requires the currently authorized session, not its embedded ID.
type AssetRef struct {
	ID        string `json:"id"`
	SessionID string `json:"sessionId"`
	SHA256    string `json:"sha256"`
	Size      int64  `json:"size"`
	MimeType  string `json:"mimeType"`
	Name      string `json:"name"`
	Kind      string `json:"kind"`
}

type AssetResolver interface {
	Resolve(context.Context, string, AssetRef) ([]byte, error)
}

type AttachmentPage struct {
	Attachments []AssetRef `json:"attachments"`
	NextCursor  string     `json:"next_cursor,omitempty"`
}

// AttachmentReader accepts opaque IDs, never paths or another session's grants.
type AttachmentReader interface {
	ListAttachments(context.Context, Session, string) (AttachmentPage, error)
	ReadAttachment(context.Context, Session, string, int64, int) (ToolOutputChunk, error)
}

// ToolOutputChunk is one bounded, UTF-8 slice of a durable tool result.
// Offsets are byte offsets and NextOffset can be used for the next read.
type ToolOutputChunk struct {
	Text       string `json:"text"`
	Offset     int64  `json:"offset"`
	NextOffset int64  `json:"nextOffset"`
	TotalBytes int64  `json:"totalBytes"`
	EOF        bool   `json:"eof"`
}

// ToolOutputStore retains full oversized text outside the model context.
// Implementations must bind both operations to the current session/workspace.
type ToolOutputStore interface {
	StoreToolOutput(context.Context, Session, string) (AssetRef, error)
	ReadToolOutput(context.Context, Session, string, int64, int) (ToolOutputChunk, error)
}

// ToolImageImporter stages inline tool images for the terminal tool receipt.
// The returned references become resolvable only after that receipt commits.
type ToolImageImporter interface {
	StageToolImages(context.Context, Session, string, string, []Content) ([]Content, error)
}

// ModelImageImporter stages one generated image. Its asset is published with
// the corresponding image_delta event, before it can be used in model history.
type ModelImageImporter interface {
	StageModelImage(context.Context, Session, string, Content) (Content, error)
}

// MediaConfig is host policy. Vision support is an explicit per-model allowlist
// and remains disabled when empty; provider names do not imply capabilities.
type MediaConfig struct {
	AudioModels  []string `json:"audioModels,omitempty"`
	VisionModels []string `json:"visionModels,omitempty"`
	// ImageGenerationModels enables the Responses image_generation tool for
	// these session model choices. It does not imply arbitrary image input.
	ImageGenerationModels []string `json:"imageGenerationModels,omitempty"`
}

func (c MediaConfig) SupportsImageGeneration(model string) bool {
	for _, allowed := range c.ImageGenerationModels {
		if model != "" && model == allowed {
			return true
		}
	}
	return false
}

func (c MediaConfig) SupportsAudio(model string) bool {
	return model != "" && slices.Contains(c.AudioModels, model)
}

func (c MediaConfig) SupportsVision(model string) bool {
	if model == "" {
		return false
	}
	for _, allowed := range c.VisionModels {
		if model == allowed {
			return true
		}
	}
	return false
}

func AssetURI(ref AssetRef) string { return "deerflow-asset://" + ref.SessionID + "/" + ref.ID }
