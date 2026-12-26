package eino

import (
	"context"
	"regexp"
	"strings"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
)

const actionReminderKey = "deerflow_action_reminder_v1"

func isActionReminder(m *schema.Message) bool { return m != nil && m.Extra[actionReminderKey] == true }

var actionRequested = regexp.MustCompile(`(?i)实施|实现|修复|修改|执行|运行|创建|写入|提交|部署|更新|安装|删除|\b(implement|fix|edit|run|create|write|update|install|delete)\b`)
var actionExcluded = regexp.MustCompile(`(?i)[?？]|仅|只需|只要|只分析|不要|先别|暂不|不需要|取消|停止|等待|确认|审批|授权|是否|建议|解释|说明|方案|如果|完成了|已完成|已执行|已修改|已成功|失败|\b(only|don't|do not|stop|cancel|wait|permission|approval|if|explain|plan|already|done|completed|failed)\b`)
var actionPromise = regexp.MustCompile(`(?i)^(?:(?:好的|收到|好)[，,。!！ ]*)?(?:我(?:现在|这就|将会|会|将|先|马上)|接下来我|现在开始|马上开始|I(?:'ll| will| am going to) )[^。.!！\n]{1,120}[。.!！]?$`)

func actionOnly(input []*schema.Message, reply *schema.Message) bool {
	if reply == nil || reply.Role != schema.Assistant || len(reply.ToolCalls)+len(reply.AssistantGenMultiContent)+len(reply.MultiContent) > 0 || outputExhausted(reply) {
		return false
	}
	if r := reply.ResponseMeta; r != nil && r.FinishReason != "" && r.FinishReason != "stop" && r.FinishReason != "end_turn" {
		return false
	}
	text := strings.TrimSpace(reply.Content)
	if !actionPromise.MatchString(text) || !actionRequested.MatchString(text) || actionExcluded.MatchString(text) {
		return false
	}
	for i := len(input) - 1; i >= 0; i-- {
		m := input[i]
		if m == nil {
			continue
		}
		if realRequest(m) {
			request := messageText(m)
			return actionRequested.MatchString(request) && !actionExcluded.MatchString(request)
		}
		if m.Role == schema.Tool || m.Role == schema.Assistant || isActionReminder(m) || isGoalContinuation(m) || isOutputContinuation(m) {
			return false
		}
	}
	return false
}

func actionRetryPolicy(base *adk.ModelRetryConfig, b *runBudget) *adk.ModelRetryConfig {
	policy := *base
	policy.ShouldRetry = func(ctx context.Context, a *adk.RetryContext) *adk.RetryDecision {
		if decision := base.ShouldRetry(ctx, a); decision != nil {
			return decision
		}
		if envDisabled("DEERFLOW_MODEL_ACTION_CONTINUE") || ctx.Err() != nil || a.Err != nil || a.RetryAttempt != 1 || !actionOnly(a.InputMessages, a.OutputMessage) || !b.canOptionalModelCall(ctx, 2048) {
			return nil
		}
		if len(model.GetCommonOptions(nil, a.Options...).Tools) == 0 {
			return nil
		}
		if feed, ok := interaction.Steering(ctx); ok && feed.Pending != nil {
			if pending, err := feed.Pending(ctx); err != nil || pending {
				return nil
			}
		}
		note := schema.UserMessage("[Host] The last reply only announced work. Continue the requested task now if authorized, or explain the blocker. Do not repeat completed work or bypass approval.")
		note.Extra = map[string]any{actionReminderKey: true}
		input := append([]*schema.Message(nil), a.InputMessages...)
		input = append(input, schema.AssistantMessage(a.OutputMessage.Content, nil), note)
		return &adk.RetryDecision{Retry: true, ModifiedInputMessages: input, RejectReason: "Only a promise of action was returned."}
	}
	return &policy
}
