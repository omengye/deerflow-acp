package eino

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
)

type compactionModel struct {
	inner         model.BaseModel[*schema.Message]
	contextWindow int
}

const maxCompactionOverflowShrinks = 3

func (m *compactionModel) Generate(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	current := fitCompactionInput(input, m.contextWindow)
	overflowShrinks := 0
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		summary, err := m.inner.Generate(ctx, current, opts...)
		if err != nil {
			if errors.Is(err, harness.ErrContextLimit) && overflowShrinks < maxCompactionOverflowShrinks {
				shrunk, ok := shrinkCompactionInput(current)
				if ok {
					overflowShrinks++
					current = shrunk
					attempt--
					continue
				}
			}
			return nil, err // Never replay provider failures or bypass budget admission.
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		failure := validateCompactionSummary(summary, attempt)
		if failure == nil {
			return summary, nil
		}
		if attempt == 2 || failure.Reason == harness.CompactionInvalid {
			return nil, failure
		}
		// Regenerate from intact input, never from the rejected partial summary.
		// The inner tracked model reserves and settles each call independently.
		retryInput := append([]*schema.Message(nil), current...)
		retryInput = append(retryInput, schema.UserMessage(compactionRetryInstruction))
		current = fitCompactionInput(retryInput, m.contextWindow)
	}
}

func cloneMessageForCompaction(m *schema.Message) *schema.Message {
	if m == nil {
		return nil
	}
	copyMsg := *m
	if len(m.Extra) > 0 {
		extra := make(map[string]any, len(m.Extra))
		for k, v := range m.Extra {
			if k == responsesOutputKey {
				continue
			}
			extra[k] = v
		}
		copyMsg.Extra = extra
	}
	if len(m.UserInputMultiContent) > 0 || len(m.AssistantGenMultiContent) > 0 || len(m.MultiContent) > 0 {
		copyMsg.UserInputMultiContent = nil
		copyMsg.AssistantGenMultiContent = nil
		copyMsg.MultiContent = nil
		if strings.TrimSpace(copyMsg.Content) == "" {
			copyMsg.Content = "[non-text media omitted for summary]"
		}
	}
	return &copyMsg
}

func truncateCompactionText(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	if maxBytes < 64 {
		end := maxBytes
		for end > 0 && !utf8.RuneStart(s[end]) {
			end--
		}
		return s[:end]
	}
	head := maxBytes * 2 / 3
	tail := maxBytes - head
	if head+tail >= len(s) {
		return s
	}
	for head > 0 && !utf8.RuneStart(s[head]) {
		head--
	}
	tailStart := len(s) - tail
	for tailStart < len(s) && !utf8.RuneStart(s[tailStart]) {
		tailStart++
	}
	return s[:head] + "\n[... truncated for summary ...]\n" + s[tailStart:]
}

func compactionFits(messages []*schema.Message, budgetTokens int64) bool {
	tokens, err := estimateModelTokens(messages, nil)
	return err == nil && tokens <= budgetTokens
}

func fitCompactionInput(input []*schema.Message, contextWindow int) []*schema.Message {
	if len(input) == 0 || contextWindow <= 0 {
		return input
	}
	reserve := max(int64(min(1500, contextWindow/3)), int64(contextWindow/5), int64(max(32, contextWindow/50)))
	maxInput := max(int64(128), int64(contextWindow)-reserve)
	if compactionFits(input, maxInput) {
		return input
	}
	candidate := make([]*schema.Message, len(input))
	for i, m := range input {
		if i == 0 || i == len(input)-1 {
			candidate[i] = m
		} else {
			candidate[i] = cloneMessageForCompaction(m)
		}
	}
	if compactionFits(candidate, maxInput) {
		return candidate
	}
	if len(candidate) <= 2 {
		return candidate
	}
	sysMsg := candidate[0]
	userInstr := candidate[len(candidate)-1]
	middle := candidate[1 : len(candidate)-1]

	// First shrink oversized middle message contents while preserving message sequence.
	for _, capBytes := range []int{8 * 1024, 2 * 1024, 512} {
		for i, m := range middle {
			if m == nil {
				continue
			}
			changed := false
			cp := *m
			if len(cp.Content) > capBytes {
				cp.Content = truncateCompactionText(cp.Content, capBytes)
				changed = true
			}
			if len(cp.ToolCalls) > 0 {
				calls := make([]schema.ToolCall, len(cp.ToolCalls))
				for j, tc := range cp.ToolCalls {
					if len(tc.Function.Arguments) > capBytes {
						tc.Function.Arguments = truncateCompactionText(tc.Function.Arguments, capBytes)
						changed = true
					}
					calls[j] = tc
				}
				if changed {
					cp.ToolCalls = calls
				}
			}
			if changed {
				middle[i] = &cp
			}
		}
		assembled := assembleCompactionInput(sysMsg, middle, userInstr, false)
		if compactionFits(assembled, maxInput) {
			return assembled
		}
	}

	// Still too large: drop oldest middle messages while keeping as much recent context as fits.
	omitted := false
	for len(middle) > 1 {
		drop := max(1, len(middle)/4)
		if drop >= len(middle) {
			drop = len(middle) - 1
		}
		middle = middle[drop:]
		omitted = true
		assembled := assembleCompactionInput(sysMsg, middle, userInstr, omitted)
		if compactionFits(assembled, maxInput) {
			return assembled
		}
	}

	// Final guard: even a single remaining middle message exceeds maxInput.
	if len(middle) == 1 && middle[0] != nil {
		cp := *middle[0]
		cp.ToolCalls = nil
		targetBytes := max(128, int(maxInput)*2)
		cp.Content = truncateCompactionText(cp.Content, targetBytes)
		middle[0] = &cp
	}
	return assembleCompactionInput(sysMsg, middle, userInstr, omitted)
}

func shrinkCompactionInput(input []*schema.Message) ([]*schema.Message, bool) {
	if len(input) <= 2 {
		return nil, false
	}
	sysMsg := input[0]
	userInstr := input[len(input)-1]
	middle := append([]*schema.Message(nil), input[1:len(input)-1]...)
	if len(middle) == 0 {
		return nil, false
	}
	beforeTokens, _ := estimateModelTokens(input, nil)
	if len(middle) > 1 {
		drop := max(1, len(middle)/2)
		if drop >= len(middle) {
			drop = len(middle) - 1
		}
		middle = middle[drop:]
		assembled := assembleCompactionInput(sysMsg, middle, userInstr, true)
		afterTokens, _ := estimateModelTokens(assembled, nil)
		if afterTokens < beforeTokens {
			return assembled, true
		}
	}
	// Shrink remaining message contents by half.
	changed := false
	for i, m := range middle {
		if m == nil {
			continue
		}
		cp := *m
		if len(cp.Content) > 256 {
			cp.Content = truncateCompactionText(cp.Content, len(cp.Content)/2)
			changed = true
		}
		if len(cp.ToolCalls) > 0 {
			calls := make([]schema.ToolCall, len(cp.ToolCalls))
			for j, tc := range cp.ToolCalls {
				if len(tc.Function.Arguments) > 256 {
					tc.Function.Arguments = truncateCompactionText(tc.Function.Arguments, len(tc.Function.Arguments)/2)
					changed = true
				}
				calls[j] = tc
			}
			cp.ToolCalls = calls
		}
		middle[i] = &cp
	}
	if !changed {
		return nil, false
	}
	return assembleCompactionInput(sysMsg, middle, userInstr, true), true
}

func assembleCompactionInput(sysMsg *schema.Message, middle []*schema.Message, userInstr *schema.Message, omitted bool) []*schema.Message {
	out := make([]*schema.Message, 0, len(middle)+3)
	out = append(out, sysMsg)
	if omitted {
		out = append(out, schema.UserMessage("[Earlier conversation messages omitted due to context window limit.]"))
	}
	out = append(out, middle...)
	out = append(out, userInstr)
	return out
}

func (m *compactionModel) Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	summary, err := m.Generate(ctx, input, opts...)
	if err != nil {
		return nil, err
	}
	return schema.StreamReaderFromArray([]*schema.Message{summary}), nil
}

func validateCompactionSummary(summary *schema.Message, attempts int) *harness.CompactionError {
	failure := &harness.CompactionError{Reason: harness.CompactionInvalid, Attempts: attempts}
	if summary == nil {
		return failure
	}
	failure.SummaryBytes = len(summary.Content)
	if summary.ResponseMeta != nil {
		switch summary.ResponseMeta.FinishReason {
		case "stop", "end_turn", "length", "max_tokens", "tool_calls", "content_filter":
			failure.FinishReason = summary.ResponseMeta.FinishReason
		}
	}
	switch {
	case summary.Role != schema.Assistant || len(summary.ToolCalls) != 0 || len(summary.AssistantGenMultiContent) != 0 || !utf8.ValidString(summary.Content):
	case outputExhausted(summary):
		failure.Reason = harness.CompactionTruncated
	case strings.TrimSpace(summary.Content) == "":
		failure.Reason = harness.CompactionEmpty
	case len(summary.Content) > maxSummaryBytes:
		failure.Reason = harness.CompactionOversized
	default:
		return nil
	}
	return failure
}

// Hidden summaries have their own non-thinking policy. Only send switches
// declared by the host; normal answers and role recipes remain unchanged.
func compactionTuningWith(snap ModelCatalog, selectedModel string) *roleModelTuning {
	provider := snap.Provider
	api := snap.API
	if route, ok := snap.ModelRoutes[selectedModel]; ok {
		provider = route.Provider
		api = route.API
	}
	tuning := &roleModelTuning{api: api, provider: strings.ToLower(provider)}
	switch snap.ModelThinking[selectedModel].Parameter {
	case "enable_thinking":
		tuning.extraFields = map[string]any{"enable_thinking": false}
	case "thinking_type":
		tuning.extraFields = map[string]any{"thinking": map[string]any{"type": "disabled"}}
	case "reasoning_effort":
		tuning.effort = "none"
	default:
		return nil
	}
	return tuning
}
