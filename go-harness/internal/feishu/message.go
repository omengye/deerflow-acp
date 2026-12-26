package feishu

import (
	"encoding/json"
	"strconv"
	"strings"

	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	"github.com/omengye/deerflow-acp/go-harness/channelproto"
)

// Only allow opaque platform identifiers, including when interpolating a
// message ID into the SDK's REST path or composing tenant-scoped identities.
func identifier(value, prefix string) bool {
	if len(value) <= len(prefix) || len(value) > 128 || !strings.HasPrefix(value, prefix) {
		return false
	}
	for _, r := range value {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

func value(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

type replyContext struct {
	Message string `json:"message_id"`
	Chat    string `json:"chat_id"`
	Sender  string `json:"sender"`
	Thread  string `json:"thread_id,omitempty"`
	Parent  string `json:"parent_id,omitempty"`
	Root    string `json:"root_id,omitempty"`
}

type resourceSource struct {
	MessageID string `json:"message_id"`
	FileKey   string `json:"file_key"`
	Type      string `json:"type"` // "image" or "file"
}

func marshalResourceSource(messageID, fileKey, resourceType string) (json.RawMessage, bool) {
	if !identifier(messageID, "om_") || !identifier(fileKey, "") || (resourceType != "image" && resourceType != "file") {
		return nil, false
	}
	raw, err := json.Marshal(resourceSource{MessageID: messageID, FileKey: fileKey, Type: resourceType})
	if err != nil || len(raw) > channelproto.MaxInboundSourceBytes {
		return nil, false
	}
	return raw, true
}

func normalize(appID string, e *larkim.P2MessageReceiveV1) (channelproto.Message, bool) {
	if e == nil || e.EventV2Base == nil || e.EventV2Base.Header == nil || e.Event == nil || e.Event.Message == nil || e.Event.Sender == nil {
		return channelproto.Message{}, false
	}
	header := e.EventV2Base.Header
	if header.AppID != appID || header.EventType != "im.message.receive_v1" {
		return channelproto.Message{}, false
	}
	m, s, tenant := e.Event.Message, e.Event.Sender, header.TenantKey
	if value(m.ChatType) != "p2p" || value(s.SenderType) != "user" || s.SenderId == nil ||
		!identifier(tenant, "") || (s.TenantKey != nil && *s.TenantKey != tenant) ||
		!identifier(value(s.SenderId.OpenId), "ou_") || !identifier(value(m.MessageId), "om_") || !identifier(value(m.ChatId), "oc_") {
		return channelproto.Message{}, false
	}
	created, err := strconv.ParseInt(value(m.CreateTime), 10, 64)
	if err != nil || created <= 0 {
		return channelproto.Message{}, false
	}
	to := replyContext{Message: *m.MessageId, Chat: *m.ChatId, Sender: tenant + ":" + *s.SenderId.OpenId,
		Thread: value(m.ThreadId), Parent: value(m.ParentId), Root: value(m.RootId)}
	if len(to.Thread) > 128 || len(to.Parent) > 128 || len(to.Root) > 128 {
		return channelproto.Message{}, false
	}
	raw, _ := json.Marshal(to)
	msg := channelproto.Message{ID: tenant + ":" + to.Message, CreatedMS: created, Sender: to.Sender, Conversation: to.Chat, Context: string(raw)}
	// Feishu's reply event contains the parent's ID, not its complete text.
	// Returning Unsupported with empty text also keeps /pair out of admission.
	if to.Parent != "" || to.Root != "" || m.Content == nil || len(*m.Content) > 100000 {
		msg.Unsupported = true
		return msg, true
	}
	switch value(m.MessageType) {
	case "text":
		var body struct {
			Text string `json:"text"`
		}
		if json.Unmarshal([]byte(*m.Content), &body) != nil ||
			strings.TrimSpace(body.Text) == "" || len(body.Text) > 16384 ||
			strings.HasPrefix(strings.TrimSpace(body.Text), "/pair ") && value(m.UpdateTime) != "" && value(m.UpdateTime) != value(m.CreateTime) {
			msg.Unsupported = true
		} else {
			msg.Text = body.Text
		}
	case "image":
		var body struct {
			ImageKey string `json:"image_key"`
		}
		if json.Unmarshal([]byte(*m.Content), &body) != nil {
			msg.Unsupported = true
			return msg, true
		}
		src, ok := marshalResourceSource(to.Message, body.ImageKey, "image")
		if !ok {
			msg.Unsupported = true
			return msg, true
		}
		msg.Attachments = []channelproto.InboundAttachment{{ID: "0", Kind: "image", Source: src}}
	case "file":
		var body struct {
			FileKey  string `json:"file_key"`
			FileName string `json:"file_name"`
		}
		if json.Unmarshal([]byte(*m.Content), &body) != nil {
			msg.Unsupported = true
			return msg, true
		}
		src, ok := marshalResourceSource(to.Message, body.FileKey, "file")
		if !ok {
			msg.Unsupported = true
			return msg, true
		}
		msg.Attachments = []channelproto.InboundAttachment{{
			ID:     "0",
			Kind:   "file",
			Name:   channelproto.SanitizeFileName(body.FileName, "attachment"),
			Source: src,
		}}
	case "audio":
		var body struct {
			FileKey  string `json:"file_key"`
			Duration int64  `json:"duration"`
		}
		if json.Unmarshal([]byte(*m.Content), &body) != nil {
			msg.Unsupported = true
			return msg, true
		}
		src, ok := marshalResourceSource(to.Message, body.FileKey, "file")
		if !ok {
			msg.Unsupported = true
			return msg, true
		}
		msg.Attachments = []channelproto.InboundAttachment{{
			ID:         "0",
			Kind:       "voice",
			MimeType:   "audio/ogg",
			DurationMS: body.Duration,
			Source:     src,
		}}
	case "post":
		text, attachments, ok := parsePostContent(to.Message, *m.Content)
		if !ok || len(text) > 16384 || (strings.TrimSpace(text) == "" && len(attachments) == 0) {
			msg.Unsupported = true
			return msg, true
		}
		msg.Text = text
		msg.Attachments = attachments
	default:
		msg.Unsupported = true
	}
	return msg, true
}

type postNode struct {
	Tag      string `json:"tag"`
	Text     string `json:"text"`
	Href     string `json:"href"`
	UserName string `json:"user_name"`
	ImageKey string `json:"image_key"`
}

type postBody struct {
	Title   string       `json:"title"`
	Content [][]postNode `json:"content"`
}

func parsePostContent(messageID, raw string) (string, []channelproto.InboundAttachment, bool) {
	var body postBody
	if json.Unmarshal([]byte(raw), &body) != nil {
		return "", nil, false
	}
	if body.Title == "" && len(body.Content) == 0 {
		var localized map[string]postBody
		if json.Unmarshal([]byte(raw), &localized) == nil {
			for _, key := range []string{"zh_cn", "en_us", "ja_jp"} {
				if v, ok := localized[key]; ok && (v.Title != "" || len(v.Content) > 0) {
					body = v
					break
				}
			}
			if body.Title == "" && len(body.Content) == 0 {
				for _, v := range localized {
					if v.Title != "" || len(v.Content) > 0 {
						body = v
						break
					}
				}
			}
		}
	}
	var text strings.Builder
	if title := strings.TrimSpace(body.Title); title != "" {
		text.WriteString(title)
		text.WriteString("\n\n")
	}
	var attachments []channelproto.InboundAttachment
	for _, line := range body.Content {
		var lineText strings.Builder
		for _, node := range line {
			switch node.Tag {
			case "text", "md":
				lineText.WriteString(node.Text)
			case "a":
				if node.Text != "" {
					lineText.WriteString(node.Text)
				}
				if node.Href != "" {
					if node.Text != "" {
						lineText.WriteString(" (")
						lineText.WriteString(node.Href)
						lineText.WriteByte(')')
					} else {
						lineText.WriteString(node.Href)
					}
				}
			case "at":
				if node.UserName != "" {
					lineText.WriteByte('@')
					lineText.WriteString(node.UserName)
				}
			case "img":
				src, ok := marshalResourceSource(messageID, node.ImageKey, "image")
				if !ok || len(attachments) >= channelproto.MaxInboundAttachments {
					return "", nil, false
				}
				attachments = append(attachments, channelproto.InboundAttachment{
					ID:     strconv.Itoa(len(attachments)),
					Kind:   "image",
					Source: src,
				})
			case "media":
				return "", nil, false
			}
		}
		if s := strings.TrimSpace(lineText.String()); s != "" {
			text.WriteString(s)
			text.WriteByte('\n')
		}
	}
	return strings.TrimSpace(text.String()), attachments, true
}
