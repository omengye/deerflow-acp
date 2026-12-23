package deerflow

import (
	"context"
	"strings"
	"sync"

	"github.com/omengye/deerflow-acp/go-harness/channelproto"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/automation"
	"github.com/omengye/deerflow-acp/go-harness/internal/channels"
	"github.com/omengye/deerflow-acp/go-harness/internal/session"
)

// Only committed output events from this invocation are considered. Never scan
// old session artifacts, parse arbitrary Markdown paths, or forward view_image.
type channelAttachments struct {
	mu      sync.Mutex
	session string
	refs    []harness.AssetRef
	omitted bool
}

func (c *channelAttachments) observe(e harness.RunEvent) {
	if e.SessionID != c.session || (e.Kind != "image_delta" && (e.Kind != "tool_end" || e.Status != "completed" || e.ToolName == "view_image")) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, content := range e.Content {
		ref := content.Asset
		if ref == nil || ref.SessionID != c.session || ref.ID == "" || ref.SHA256 == "" {
			continue
		}
		image := content.Type == "image" && ref.Kind == harness.AssetImage && strings.HasPrefix(ref.MimeType, "image/")
		published := e.Kind == "tool_end" && e.ToolName == "present_files" && content.Type == "resource_link" && ref.Kind == harness.AssetArtifact
		if !image && !published {
			continue
		}
		// Two named deliverables can contain identical bytes. Native image
		// messages have no filename and keep their existing digest dedupe.
		duplicate := false
		for _, saved := range c.refs {
			if saved.SHA256 == ref.SHA256 && channels.NativeImage(saved) == channels.NativeImage(*ref) &&
				(channels.NativeImage(saved) || saved.Name == ref.Name) {
				duplicate = true
				break
			}
		}
		if duplicate {
			continue
		}
		if len(c.refs) == channelproto.MaxReplyAttachments {
			c.omitted = true
			continue
		}
		c.refs = append(c.refs, *ref)
	}
}

func (c *channelAttachments) finish(out *automation.Outcome) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out.Attachments = append([]harness.AssetRef(nil), c.refs...)
	if c.omitted {
		out.Text += "\n本次附件数量超过渠道上限，其余文件请在桌面会话查看。"
	}
}

func (c *Client) channelAttachmentPath(ctx context.Context, sessionID, workspace string, ref harness.AssetRef) (string, error) {
	if sessionID == "" || ref.SessionID != sessionID || ref.Size <= 0 || (ref.Kind != harness.AssetImage && ref.Kind != harness.AssetArtifact) {
		return "", harness.ErrInvalidInput
	}
	if channels.NativeImage(ref) {
		if ref.Size > channelproto.MaxImageBytes || !channelproto.ImageMIME(ref.MimeType) {
			return "", harness.ErrInvalidInput
		}
	} else if ref.Size > channelproto.MaxFileBytes || !channelproto.ValidFileName(ref.Name) {
		return "", harness.ErrInvalidInput
	}
	x, err := c.service.Store.Session(ctx, sessionID)
	if err != nil {
		return "", err
	}
	if !session.SameWorkspace(x.CWD, workspace) {
		return "", harness.ErrPermissionDenied
	}
	return c.assets.SnapshotPath(ctx, sessionID, ref)
}
