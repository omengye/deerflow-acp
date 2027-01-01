package provider

import (
	"bytes"
	"math"

	"github.com/omengye/deerflow-acp/go-harness/internal/toolargs"
	openai "github.com/openai/openai-go/v3"
	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

// The Chat connector reports ErrNoTextOrToolContent for an explicit empty
// assistant turn as well as for responses with no usable content. Preserve
// only the former, with a verified stop and a complete usage record. Never
// turn a truncated stream, hidden reasoning, or dropped tool into success.
func (a *attempt) emptyAssistantTurn() *model.LLMResponse {
	if !a.stream || !bytes.HasSuffix(bytes.TrimSpace(a.raw.Bytes()), []byte("data: [DONE]")) {
		return nil
	}
	stream := replay[openai.ChatCompletionChunk](a)
	defer stream.Close()
	var assistant, empty, stop bool
	var usage *genai.GenerateContentResponseUsageMetadata
	for stream.Next() {
		chunk := stream.Current()
		if !toolargs.ADKObject([]byte(chunk.RawJSON()), false) || len(chunk.Choices) > 1 || usage != nil {
			return nil
		}
		for _, c := range chunk.Choices {
			d := c.Delta
			if stop || c.Index != 0 || (d.Role != "" && d.Role != "assistant") || d.Content != "" ||
				d.JSON.Audio.Valid() || d.JSON.FunctionCall.Valid() || d.JSON.Refusal.Valid() || d.JSON.ToolCalls.Valid() ||
				len(d.JSON.ExtraFields) != 0 || len(c.JSON.ExtraFields) != 0 {
				return nil
			}
			assistant = assistant || d.Role == "assistant"
			empty = empty || d.JSON.Content.Valid()
			if c.FinishReason != "" {
				if c.FinishReason != "stop" {
					return nil
				}
				stop = true
			}
		}
		if chunk.JSON.Usage.Valid() {
			u := chunk.Usage
			cached := u.PromptTokensDetails.CachedTokens
			if !stop || u.TotalTokens <= 0 || u.TotalTokens > math.MaxInt32 || u.PromptTokens <= 0 || u.PromptTokens > u.TotalTokens ||
				u.CompletionTokens != u.TotalTokens-u.PromptTokens || u.CompletionTokensDetails.ReasoningTokens != 0 || cached < 0 || cached > u.PromptTokens {
				return nil
			}
			usage = &genai.GenerateContentResponseUsageMetadata{PromptTokenCount: int32(u.PromptTokens), CandidatesTokenCount: int32(u.CompletionTokens), TotalTokenCount: int32(u.TotalTokens), CachedContentTokenCount: int32(cached)}
		}
	}
	if stream.Err() != nil || !assistant || !empty || !stop || usage == nil {
		return nil
	}
	return &model.LLMResponse{Content: &genai.Content{Role: genai.RoleModel}, TurnComplete: true, FinishReason: genai.FinishReasonStop, UsageMetadata: usage}
}
