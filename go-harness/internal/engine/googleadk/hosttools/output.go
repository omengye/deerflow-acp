package hosttools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/provider"
	"github.com/omengye/deerflow-acp/go-harness/internal/hosttool"
	"github.com/omengye/deerflow-acp/go-harness/internal/progress"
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
	carrier, ok := err.(hosttool.ContentError)
	var terminal *harness.ToolExecutionFailedError
	if !ok || !errors.As(err, &terminal) {
		return maskedError(err)
	}
	out := carrier.ToolContent()
	if out == nil || len(out) != 1 || out[0].Type != "text" || len(out[0].Text) > 512 {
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
	if json.Unmarshal([]byte(out[0].Text), &envelope) == nil && envelope.IsError &&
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
	if preview == text {
		if fields := structuredResult(p, preview); fields != nil {
			return fields, nil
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
	digestSuffix := ""
	if p.TrustedBuiltin && (p.ToolName == "execute" || p.ToolName == "bash") {
		digestSuffix = "; commandDigest=" + progress.CommandFingerprint(text)
	}
	note := fmt.Sprintf("[Tool output: %d UTF-8 bytes. Showing the beginning and end.%s]", len(text), digestSuffix)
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
		note = fmt.Sprintf("[Tool output: %d UTF-8 bytes. Session snapshot contains %d bytes. Read with read_tool_output using id=%q and offset=0.%s]", len(text), end, ref.ID, digestSuffix)
	}
	if p.TrustedBuiltin && (p.ToolName == "execute" || p.ToolName == "bash") {
		if excerpt := commandExcerpt(text, max(head+tail, 2<<10)); excerpt != "" {
			return fmt.Sprintf("%s\n%s", note, excerpt), nil
		}
	}
	return fmt.Sprintf("%s\n%s\n[... %d bytes omitted ...]\n%s", note, text[:head], len(text)-head-tail, text[len(text)-tail:]), nil
}

// enhancedResult never serializes an untrusted enhanced tool part into ADK
// history. Inline images are staged first and become public only at tool_end.
func (s *Set) enhancedResult(ctx agent.Context, p harness.PermissionRequest, result []harness.Content) (map[string]any, error) {
	if result == nil {
		return nil, harness.ErrInvalidInput
	}
	var content, raw []harness.Content
	var slots []int
	var texts []string
	for _, part := range result {
		if part.OutputURI != "" {
			return nil, harness.ErrInvalidInput
		}
		switch part.Type {
		case "text":
			if part.Asset != nil || part.URI != "" || part.Data != "" {
				return nil, harness.ErrInvalidInput
			}
			value := secrets.MaskOutput(strings.ToValidUTF8(part.Text, "\ufffd"))
			texts = append(texts, value)
			content = append(content, harness.Content{Type: "text", Text: value})
		case "image", "resource_link":
			if part.Text != "" {
				return nil, harness.ErrInvalidInput
			}
			if part.Data != "" {
				if part.Type != "image" || part.URI != "" || part.Asset != nil || part.MimeType == "" || s.cfg.ToolImageImporter == nil {
					return nil, harness.ErrInvalidInput
				}
				slots = append(slots, len(content))
				raw = append(raw, harness.Content{Type: "image", Data: part.Data, MimeType: part.MimeType})
				content = append(content, harness.Content{})
				continue
			}
			if part.Asset == nil {
				u, err := url.Parse(part.URI)
				if part.Type != "resource_link" || err != nil || u.Host == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") || strings.HasPrefix(part.MimeType, "image/") {
					return nil, harness.ErrInvalidInput
				}
				link := secrets.MaskOutput(u.String())
				texts = append(texts, link)
				content = append(content, harness.Content{Type: "resource_link", URI: link, MimeType: part.MimeType})
				continue
			}
			ref := *part.Asset
			kind := harness.AssetFile
			if part.Type == "image" {
				kind = harness.AssetImage
			}
			if ref.Kind != kind || part.URI != harness.AssetURI(ref) || ref.MimeType != part.MimeType {
				return nil, harness.ErrInvalidInput
			}
			if err := provider.ValidateAsset(ref, p.SessionID); err != nil {
				return nil, err
			}
			content = append(content, harness.Content{Type: part.Type, URI: part.URI, MimeType: ref.MimeType, Asset: &ref, Name: ref.Name, Size: &ref.Size})
			if part.Type == "resource_link" {
				texts = append(texts, part.URI)
			}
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
		if preview == content[0].Text {
			if fields := structuredResult(p, preview); fields != nil {
				return fields, nil
			}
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

// recordErrorContent safely sanitizes and records text/image evidence returned
// alongside an application failure (e.g. MCP IsError) so both tool_end and
// model feedback retain masked diagnostics without trusting raw binary parts.
func (s *Set) recordErrorContent(ctx agent.Context, p harness.PermissionRequest, parts []harness.Content) error {
	var safe []harness.Content
	var raw []harness.Content
	var slots []int
	for _, part := range parts {
		if part.OutputURI != "" {
			continue
		}
		switch part.Type {
		case "text":
			if part.Asset != nil || part.URI != "" || part.Data != "" || part.Text == "" {
				continue
			}
			safe = append(safe, harness.Content{Type: "text", Text: secrets.MaskOutput(strings.ToValidUTF8(part.Text, "\ufffd"))})
		case "image":
			if part.Data != "" && part.URI == "" && part.Asset == nil && part.MimeType != "" && s.cfg.ToolImageImporter != nil {
				slots = append(slots, len(safe))
				raw = append(raw, harness.Content{Type: "image", Data: part.Data, MimeType: part.MimeType})
				safe = append(safe, harness.Content{})
			}
		}
	}
	if len(raw) > 0 {
		imported, err := s.cfg.ToolImageImporter.StageToolImages(ctx, s.cfg.Request.Session, p.RunID, p.ToolCallID, raw)
		if err == nil && len(imported) == len(slots) {
			for i, item := range imported {
				if item.Type == "image" && item.Data == "" && item.Asset != nil && item.URI == harness.AssetURI(*item.Asset) && item.MimeType == item.Asset.MimeType {
					safe[slots[i]] = item
				}
			}
		}
		filtered := safe[:0]
		for _, item := range safe {
			if item.Type != "" {
				filtered = append(filtered, item)
			}
		}
		safe = filtered
	}
	if len(safe) == 0 {
		return nil
	}
	return s.guard.RecordResult(ctx, safe)
}
