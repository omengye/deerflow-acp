package channelproto

const FeishuMaxImageBytes int64 = 10 << 20

// FeishuDescriptor is shared with the host so discovering a disabled bundled
// channel does not start its executable or link the provider SDK into the host.
func FeishuDescriptor() Descriptor {
	return Descriptor{
		ID: "feishu", Name: "飞书", Version: "1.1.0", Protocol: Version,
		Login: []string{"token"}, Messages: []string{"text"},
		RequiresReplyContext: true, IndependentPoll: true,
		OutboundFiles: true, OutboundImages: true,
		Fields: []Field{
			{Key: "app_id", Label: "App ID", Login: true, Required: true},
			{Key: "app_secret", Label: "App Secret", Login: true, Required: true, Secret: true},
		},
	}
}
