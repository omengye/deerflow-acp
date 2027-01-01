package hosttools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/provider"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
	"google.golang.org/adk/v2/agent"
)

// Only the local adapter's typed terminal failure may select a fixed message.
// Never echo arbitrary remote text. Keep the original chain for receipts.
type teamFailure struct {
	cause   error
	message string
}

func (e teamFailure) Error() string { return e.message }
func (e teamFailure) Unwrap() error { return e.cause }

func (s *Set) teamResult(p harness.PermissionRequest) bool {
	return p.MCPServer == "agent-team" && !p.TrustedBuiltin && s.cfg.Request.Session.Team != nil &&
		s.allows(p.ToolName, false, p.MCPServer, p.MCPTool)
}

func (s *Set) enhancedError(p harness.PermissionRequest, err error) error {
	if !s.teamResult(p) {
		return maskedError(err)
	}
	carrier, ok := err.(interface{ EnhancedToolResult() *schema.ToolResult })
	var terminal *harness.ToolExecutionFailedError
	if !ok || !errors.As(err, &terminal) {
		return maskedError(err)
	}
	out := carrier.EnhancedToolResult()
	if out == nil || len(out.Parts) != 1 || out.Parts[0].Type != schema.ToolPartTypeText || len(out.Parts[0].Text) > 512 {
		return maskedError(err)
	}
	var envelope struct {
		IsError bool                          `json:"isError"`
		Content []struct{ Type, Text string } `json:"content"`
	}
	var expected string
	switch p.MCPTool {
	case "read_team_result":
		expected = "the requested team record is unavailable"
	case "submit_verdict":
		expected = "verdict conflict"
	default:
		return maskedError(err)
	}
	if json.Unmarshal([]byte(out.Parts[0].Text), &envelope) == nil && envelope.IsError &&
		len(envelope.Content) == 1 && envelope.Content[0].Type == "text" && envelope.Content[0].Text == expected {
		return teamFailure{err, expected}
	}
	return maskedError(err)
}

// The Team client reads an MCP text envelope, including the receipt and
// pagination cursor in its text field. Project only that field after masking
// and preview limits. Never treat embedded JSON as ADK control metadata.
func (s *Set) teamEnvelope(p harness.PermissionRequest, preview string) map[string]any {
	if !s.teamResult(p) {
		return nil
	}
	var envelope struct {
		IsError bool                          `json:"isError"`
		Content []struct{ Type, Text string } `json:"content"`
	}
	if json.Unmarshal([]byte(preview), &envelope) != nil || envelope.IsError || len(envelope.Content) != 1 || envelope.Content[0].Type != "text" || envelope.Content[0].Text == "" {
		return nil
	}
	return map[string]any{"content": []any{map[string]any{"type": "text", "text": envelope.Content[0].Text}}}
}

func (s *Set) textResult(ctx agent.Context, p harness.PermissionRequest, text string) (map[string]any, error) {
	text = secrets.MaskOutput(strings.ToValidUTF8(text, "\ufffd"))
	if err := s.guard.RecordResult(ctx, []harness.Content{{Type: "text", Text: text}}); err != nil {
		return nil, err
	}
	preview, err := s.preview(ctx, p, text)
	if err != nil {
		return nil, err
	}
	if p.TrustedBuiltin {
		switch p.ToolName {
		case "background_agent", "task_status", "task_wait", "task_send", "task_cancel":
			return taskResult(preview), nil
		}
	}
	return map[string]any{"result": preview}, nil
}

func (s *Set) preview(ctx context.Context, p harness.PermissionRequest, text string) (string, error) {
	if p.ToolName == "read_tool_output" || len(text) <= 8<<10 && s.guard.ReserveInline(len(text)) {
		return text, nil
	}
	head, tail := 3<<10, 1<<10
	if !s.guard.ReserveInline(head + tail) {
		head, tail = 1<<10, 512
		s.guard.ReserveInline(head + tail)
	}
	if head+tail >= len(text) {
		return text, nil
	}
	for head > 0 && !utf8.RuneStart(text[head]) {
		head--
	}
	for tail > 0 && !utf8.RuneStart(text[len(text)-tail]) {
		tail--
	}
	note := fmt.Sprintf("[Tool output: %d UTF-8 bytes. Showing the beginning and end.]", len(text))
	if s.cfg.ToolOutputStore != nil && s.local["read_tool_output"] != nil {
		end := min(len(text), 4<<20)
		for end < len(text) && end > 0 && !utf8.RuneStart(text[end]) {
			end--
		}
		ref, err := s.cfg.ToolOutputStore.StoreToolOutput(ctx, s.cfg.Request.Session, text[:end])
		if err != nil {
			return "", err
		}
		if ref.Kind != harness.AssetToolOutput || ref.SessionID != p.SessionID || ref.ID == "" {
			return "", harness.ErrPermissionDenied
		}
		note = fmt.Sprintf("[Tool output: %d UTF-8 bytes. Session snapshot contains %d bytes. Read with read_tool_output using id=%q and offset=0.]", len(text), end, ref.ID)
	}
	return fmt.Sprintf("%s\n%s\n[... %d bytes omitted ...]\n%s", note, text[:head], len(text)-head-tail, text[len(text)-tail:]), nil
}

// enhancedResult never serializes an untrusted enhanced tool part into ADK
// history. Inline images are staged first and become public only at tool_end.
func (s *Set) enhancedResult(ctx agent.Context, p harness.PermissionRequest, result *schema.ToolResult) (map[string]any, error) {
	if result == nil {
		return nil, harness.ErrInvalidInput
	}
	var content, raw []harness.Content
	var slots []int
	var texts []string
	for _, part := range result.Parts {
		if part.Audio != nil || part.Video != nil {
			return nil, harness.ErrInvalidInput
		}
		switch part.Type {
		case schema.ToolPartTypeText:
			if part.Image != nil || part.File != nil {
				return nil, harness.ErrInvalidInput
			}
			value := secrets.MaskOutput(strings.ToValidUTF8(part.Text, "\ufffd"))
			texts = append(texts, value)
			content = append(content, harness.Content{Type: "text", Text: value})
		case schema.ToolPartTypeImage:
			if part.Image == nil || part.Text != "" || part.File != nil || len(part.Image.Extra) > 0 {
				return nil, harness.ErrInvalidInput
			}
			if data := part.Image.Base64Data; data != nil {
				if part.Image.URL != nil || len(part.Extra) > 0 || part.Image.MIMEType == "" || s.cfg.ToolImageImporter == nil {
					return nil, harness.ErrInvalidInput
				}
				slots = append(slots, len(content))
				raw = append(raw, harness.Content{Type: "image", Data: *data, MimeType: part.Image.MIMEType})
				content = append(content, harness.Content{})
				continue
			}
			item, err := mediaReference(p.SessionID, part.Image.URL, part.Image.MIMEType, part.Extra, harness.AssetImage)
			if err != nil {
				return nil, err
			}
			content = append(content, item)
		case schema.ToolPartTypeFile:
			if part.File == nil || part.Image != nil || part.Text != "" || part.File.Base64Data != nil || part.File.URL == nil {
				return nil, harness.ErrInvalidInput
			}
			if len(part.Extra) == 0 {
				u, err := url.Parse(*part.File.URL)
				if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") || strings.HasPrefix(part.File.MIMEType, "image/") {
					return nil, harness.ErrInvalidInput
				}
				link := secrets.MaskOutput(u.String())
				texts = append(texts, link)
				content = append(content, harness.Content{Type: "resource_link", URI: link, MimeType: part.File.MIMEType})
				continue
			}
			item, err := mediaReference(p.SessionID, part.File.URL, part.File.MIMEType, part.Extra, harness.AssetFile)
			if err != nil {
				return nil, err
			}
			content = append(content, item)
			texts = append(texts, item.URI)
		default:
			return nil, harness.ErrInvalidInput
		}
	}
	if len(raw) > 0 {
		imported, err := s.cfg.ToolImageImporter.StageToolImages(ctx, s.cfg.Request.Session, p.RunID, p.ToolCallID, raw)
		if err != nil {
			return nil, err
		}
		if len(imported) != len(slots) {
			return nil, harness.ErrInvalidInput
		}
		for i, item := range imported {
			if item.Type != "image" || item.Data != "" || item.Asset == nil || item.URI != harness.AssetURI(*item.Asset) || item.MimeType != item.Asset.MimeType {
				return nil, harness.ErrInvalidInput
			}
			content[slots[i]] = item
		}
	}
	var images []harness.AssetRef
	var size int64
	for _, item := range content {
		if item.Type != "image" {
			continue
		}
		if item.Asset.Kind != harness.AssetImage {
			return nil, harness.ErrInvalidInput
		}
		if err := provider.ValidateAsset(*item.Asset, p.SessionID); err != nil {
			return nil, err
		}
		size += item.Asset.Size
		images = append(images, *item.Asset)
		if len(images) > harness.MaxInputImagesPerTurn || size > harness.MaxInputImageTotalBytes {
			return nil, harness.ErrInvalidInput
		}
	}
	if err := s.guard.RecordResult(ctx, content); err != nil {
		return nil, err
	}
	preview, err := s.preview(ctx, p, strings.Join(texts, "\n\n"))
	if err != nil {
		return nil, err
	}
	if len(content) == 1 && content[0].Type == "text" {
		if envelope := s.teamEnvelope(p, preview); envelope != nil {
			return envelope, nil
		}
	}
	reply := map[string]any{"result": preview}
	if len(images) > 0 {
		reply["deerflow_tool_images"] = images
		if preview == "" {
			reply["result"] = fmt.Sprintf("Tool returned %d image(s).", len(images))
		}
	}
	return reply, nil
}

func mediaReference(sessionID string, uri *string, mime string, extra map[string]any, kind string) (harness.Content, error) {
	raw, _ := extra["deerflow_asset_ref"].(string)
	var ref harness.AssetRef
	if len(extra) != 1 || json.Unmarshal([]byte(raw), &ref) != nil || uri == nil || *uri != harness.AssetURI(ref) || ref.Kind != kind || ref.MimeType != mime {
		return harness.Content{}, harness.ErrInvalidInput
	}
	if err := provider.ValidateAsset(ref, sessionID); err != nil {
		return harness.Content{}, err
	}
	typ := "resource_link"
	if kind == harness.AssetImage {
		typ = "image"
	}
	return harness.Content{Type: typ, URI: *uri, MimeType: mime, Asset: &ref, Name: ref.Name, Size: &ref.Size}, nil
}
