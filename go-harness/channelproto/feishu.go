package channelproto

const FeishuMaxImageBytes int64 = 10 << 20

// FeishuDescriptor is shared with the host so discovering a disabled bundled
// channel does not start its executable or link the provider SDK into the host.
func FeishuDescriptor() Descriptor {
	return Descriptor{
		ID: "feishu", Name: "飞书", Version: "1.2.0", Protocol: Version,
		Login: []string{"token"}, Messages: []string{"text", "image", "file", "voice"},
		RequiresReplyContext: true, IndependentPoll: true,
		OutboundFiles: true, OutboundImages: true,
		InboundImages: true, InboundFiles: true, InboundVoice: true,
		Fields: []Field{
			{Key: "app_id", Label: "App ID", Login: true, Required: true},
			{Key: "app_secret", Label: "App Secret", Login: true, Required: true, Secret: true},
		},
	}
}
