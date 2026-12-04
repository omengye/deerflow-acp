package channels

import (
	"errors"

	"github.com/omengye/deerflow-acp/go-harness/channelproto"
)

// UserError contains only host-authored diagnostics safe for local management.
// Provider responses and database/OS errors must not be wrapped in this type.
type UserError struct{ Message string }

func (e *UserError) Error() string   { return e.Message }
func userError(message string) error { return &UserError{Message: message} }

func providerDiagnostic(err error) string {
	switch {
	case errors.Is(err, channelproto.ErrInvalidCredentials):
		return "应用凭据无效，请核对 App ID 和 App Secret 后重新连接。"
	case errors.Is(err, channelproto.ErrPermissionDenied):
		return "消息权限或应用可用范围不足，请在开放平台核对授权并发布版本。"
	case errors.Is(err, channelproto.ErrReplyUnavailable):
		return "原消息已撤回或不可见，请在桌面查看结果。"
	case errors.Is(err, channelproto.ErrRateLimited):
		return "平台发送限流，请稍后重试并在桌面查看已有结果。"
	case errors.Is(err, channelproto.ErrSendRejected):
		return "消息未能发送，请在桌面查看结果并检查应用配置。"
	default:
		return ""
	}
}
