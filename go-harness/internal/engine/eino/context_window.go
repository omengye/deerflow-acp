package eino

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"unicode"

	openaiapi "github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	openaisdk "github.com/meguminnnnnnnnn/go-openai"
	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func classifyModelContextError(err error) error {
	if err == nil || errors.Is(err, harness.ErrContextLimit) || !providerContextOverflow(err) {
		return err
	}
	return fmt.Errorf("%w: %w", harness.ErrContextLimit, err)
}

// providerContextOverflow recognizes a provider's explicit "input too long"
// rejection. Only HTTP 400 responses qualify; other failures keep their class.
func providerContextOverflow(err error) bool {
	var api *openaiapi.APIError
	if errors.As(err, &api) && api.HTTPStatusCode == 400 {
		code, _ := api.Code.(string)
		if code == "context_length_exceeded" || contextOverflowMessage(api.Message) {
			return true
		}
	}
	var request *openaisdk.RequestError
	if errors.As(err, &request) && request.HTTPStatusCode == 400 {
		if contextOverflowMessage(string(request.Body)) || request.Err != nil && contextOverflowMessage(request.Err.Error()) {
			return true
		}
	}
	return false
}

func contextOverflowMessage(message string) bool {
	message = strings.ToLower(message)
	for _, marker := range []string{
		"context_length_exceeded",
		"the input token count exceeds the maximum number of tokens allowed",
		"this model's maximum context length is",
		"prompt is too long",
		"exceed context limit",
		"exceeds the context window",
		"maximum context length",
	} {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}

// Estimates remain estimates; reported provider usage is authoritative at settlement.
// Count CJK runes separately so Chinese text is not treated as four-byte English.
func estimatedTextTokens(text []byte) int64 {
	var ascii, other int64
	for _, r := range string(text) {
		if r < 128 {
			ascii++
		} else if unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r) {
			other += 2
		} else {
			other++
		}
	}
	return (ascii+3)/4 + other
}

func estimateModelTokens(messages []*schema.Message, tools []*schema.ToolInfo) (int64, error) {
	encoded, images, err := budgetMessageEncoding(messages)
	if err != nil {
		return 0, err
	}
	schemas, err := json.Marshal(tools)
	if err != nil {
		return 0, err
	}
	return estimatedTextTokens(encoded) + estimatedTextTokens(schemas) + int64(len(messages))*8 + images, nil
}

func isSkillToolName(name string) bool {
	return name == "skill" || name == "read_skill_file" || name == "skill_inspect"
}

func splitSkillSystemInstruction(content string) (systemPart, skillPart string) {
	for _, marker := range []string{"\n# Skills System", "# Skills System", "\n# Skill 系统", "# Skill 系统"} {
		if idx := strings.Index(content, marker); idx >= 0 {
			return content[:idx], content[idx:]
		}
	}
	return content, ""
}

func estimateContextBreakdown(messages []*schema.Message, tools []*schema.ToolInfo, isMCPTool func(string) bool) (harness.ContextBreakdown, error) {
	var breakdown harness.ContextBreakdown
	for _, msg := range messages {
		if msg == nil {
			continue
		}
		encoded, mediaTokens, err := budgetMessageEncoding([]*schema.Message{msg})
		if err != nil {
			return harness.ContextBreakdown{}, err
		}
		msgTokens := estimatedTextTokens(encoded) + 8
		breakdown.Media += mediaTokens
		switch msg.Role {
		case schema.System:
			_, skillPart := splitSkillSystemInstruction(msg.Content)
			if skillPart != "" {
				skillTokens := min(msgTokens, estimatedTextTokens([]byte(skillPart)))
				breakdown.Skills += skillTokens
				breakdown.System += msgTokens - skillTokens
			} else {
				breakdown.System += msgTokens
			}
		case schema.Tool:
			if isSkillToolName(msg.ToolName) {
				breakdown.Skills += msgTokens
			} else {
				breakdown.ToolOutputs += msgTokens
			}
		default:
			if msg.Role == schema.User && strings.HasPrefix(strings.TrimSpace(msg.Content), "<previously_loaded_skill_context>") {
				breakdown.Skills += msgTokens
			} else {
				breakdown.History += msgTokens
			}
		}
	}
	for _, info := range tools {
		if info == nil {
			continue
		}
		raw, err := json.Marshal(info)
		if err != nil {
			return harness.ContextBreakdown{}, err
		}
		tokens := estimatedTextTokens(raw)
		switch {
		case isSkillToolName(info.Name):
			breakdown.Skills += tokens
		case (isMCPTool != nil && isMCPTool(info.Name)) || (info.Extra != nil && info.Extra["mcp"] != nil):
			breakdown.MCPToolSchemas += tokens
		default:
			breakdown.ToolSchemas += tokens
		}
	}
	return breakdown, nil
}

type contextSnapshot struct {
	effectiveWindow     int
	breakdown           harness.ContextBreakdown
	compactionThreshold int64
	outputReserve       int64
	estimateScale       float64
	valid               bool
}

type contextUsageCapture struct {
	mu   sync.Mutex
	last contextSnapshot
}

func (c *contextUsageCapture) record(s contextSnapshot) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.last = s
	c.mu.Unlock()
}

func (c *contextUsageCapture) snapshot() (contextSnapshot, bool) {
	if c == nil {
		return contextSnapshot{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.last, c.last.valid
}

func contextOutputReserve(window, outputLimit int) int64 {
	if window <= 0 {
		return int64(max(0, outputLimit))
	}
	return int64(min(max(0, outputLimit), window/2) + max(16, window/50))
}

func outputReserve(limit int, settings harness.AgentModelSettings) int {
	if settings.MaxTokens != nil && *settings.MaxTokens > 0 && (limit == 0 || *settings.MaxTokens < limit) {
		limit = *settings.MaxTokens
	}
	return limit
}

func windowCompaction(c harness.CompactionConfig, window, output int) harness.CompactionConfig {
	threshold := 32_000 // Only a fallback when the host has no model window.
	if window > 0 {
		// Some routes advertise an output ceiling as large as their entire window.
		// Keep room for input when planning compaction. Dispatch uses the actual
		// remaining space and can grant more output on shorter prompts.
		available := max(1, window-min(output, window/2)-max(16, window/50))
		threshold = max(1, available*3/4)
	}
	if c.ContextTokens == 0 || window > 0 && c.ContextTokens > threshold {
		c.ContextTokens = threshold
	}
	return c
}

func (m *trackedModel) windowOptions(messages []*schema.Message, opts []model.Option) ([]model.Option, error) {
	// Apply route limits even for models with no declared context window.
	// The same options reach both budget admission and the provider wire.
	common := model.GetCommonOptions(&model.Options{}, opts...)
	limit := m.outputLimits.Effective()
	if common.MaxTokens != nil && *common.MaxTokens > 0 && (limit == 0 || *common.MaxTokens < limit) {
		limit = *common.MaxTokens
	}
	if m.contextWindow == 0 {
		if limit > 0 {
			return append(append([]model.Option(nil), opts...), model.WithMaxTokens(limit)), nil
		}
		return opts, nil
	}
	tokens, err := estimateModelTokens(messages, common.Tools)
	if err != nil {
		return nil, err
	}
	remaining := int64(m.contextWindow) - tokens - int64(max(16, m.contextWindow/50))
	if remaining < 1 {
		return nil, fmt.Errorf("%w: estimated input %d exceeds configured window %d; compact history or use a larger-window model", harness.ErrContextLimit, tokens, m.contextWindow)
	}
	if limit == 0 && m.budget.limits.MaxTokens == 0 {
		return opts, nil // Unknown output capability: let the provider choose.
	}
	if limit == 0 || int64(limit) > remaining {
		limit = int(remaining)
	}
	return append(append([]model.Option(nil), opts...), model.WithMaxTokens(limit)), nil
}
