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
	var body struct {
		Text string `json:"text"`
	}
	if value(m.MessageType) != "text" || to.Parent != "" || to.Root != "" ||
		m.Content == nil || len(*m.Content) > 100000 || json.Unmarshal([]byte(*m.Content), &body) != nil ||
		strings.TrimSpace(body.Text) == "" || len(body.Text) > 16384 ||
		strings.HasPrefix(strings.TrimSpace(body.Text), "/pair ") && value(m.UpdateTime) != "" && value(m.UpdateTime) != value(m.CreateTime) {
		msg.Unsupported = true
	} else {
		msg.Text = body.Text
	}
	return msg, true
}
