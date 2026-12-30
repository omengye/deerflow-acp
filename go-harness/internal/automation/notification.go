package automation

import (
	"fmt"
	"strings"
)

// StatusLabel is the user-facing label of an occurrence status.
func StatusLabel(status string) string {
	switch status {
	case "completed":
		return "已完成"
	case "needs_attention":
		return "需要处理"
	case "skipped":
		return "已跳过"
	case "unknown":
		return "结果未知"
	case "cancelled", "canceled":
		return "已取消"
	default:
		return status
	}
}

// NotificationText renders the one push format shared by every channel. The
// session reference is included only when the user has something to inspect.
func NotificationText(spec Spec, occ Occurrence) string {
	var b strings.Builder
	title := "定时任务"
	if occ.Trigger == "manual" {
		title = "定时任务（手动运行）"
	}
	fmt.Fprintf(&b, "%s「%s」%s", title, spec.Name, StatusLabel(occ.Outcome.Status))
	if text := strings.TrimSpace(occ.Outcome.Text); text != "" {
		b.WriteString("\n\n")
		b.WriteString(text)
	} else if occ.Outcome.Status == "completed" {
		b.WriteString("\n\n（本次执行没有文字结果）")
	} else if occ.Outcome.AttentionReason != "" {
		b.WriteString("\n\n原因：")
		b.WriteString(occ.Outcome.AttentionReason)
	}
	if occ.Outcome.Status != "completed" && occ.Outcome.SessionID != "" {
		fmt.Fprintf(&b, "\n\n会话：%s", occ.Outcome.SessionID)
	}
	return b.String()
}
