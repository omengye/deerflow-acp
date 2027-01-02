package provider

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"iter"
	"math"
	"slices"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	openai "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/packages/param"
	"github.com/openai/openai-go/v3/packages/respjson"
	"github.com/openai/openai-go/v3/shared"
	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

type accChatToolCall struct {
	id   string
	name string
	args strings.Builder
}

func (l *thinLLM) buildChatParams(att *llmAttempt, req *model.LLMRequest, stream bool) (openai.ChatCompletionNewParams, error) {
	modelName := l.modelName
	if req != nil && req.Model != "" {
		modelName = req.Model
	}
	params := openai.ChatCompletionNewParams{
		Model: shared.ChatModel(modelName),
	}
	if stream {
		params.StreamOptions = openai.ChatCompletionStreamOptionsParam{
			IncludeUsage: openai.Bool(true),
		}
	}
	var msgs []openai.ChatCompletionMessageParamUnion
	if req != nil && req.Config != nil {
		cfg := req.Config
		if cfg.SystemInstruction != nil {
			var sys strings.Builder
			for _, p := range cfg.SystemInstruction.Parts {
				if p != nil && p.Text != "" {
					if sys.Len() > 0 {
						sys.WriteString("\n")
					}
					sys.WriteString(p.Text)
				}
			}
			if sys.Len() > 0 {
				msgs = append(msgs, openai.SystemMessage(sys.String()))
			}
		}
		if cfg.MaxOutputTokens > 0 {
			if l.legacy {
				params.MaxTokens = openai.Int(int64(cfg.MaxOutputTokens))
			} else {
				params.MaxCompletionTokens = openai.Int(int64(cfg.MaxOutputTokens))
			}
		}
		if cfg.Temperature != nil {
			params.Temperature = openai.Float(float64(*cfg.Temperature))
		}
		if cfg.TopP != nil {
			params.TopP = openai.Float(float64(*cfg.TopP))
		}
		if len(cfg.StopSequences) == 1 {
			params.Stop = openai.ChatCompletionNewParamsStopUnion{OfString: openai.String(cfg.StopSequences[0])}
		} else if len(cfg.StopSequences) > 1 {
			params.Stop = openai.ChatCompletionNewParamsStopUnion{OfStringArray: cfg.StopSequences}
		}
		if effort := thinkingEffortFromConfig(cfg); effort != "" {
			params.ReasoningEffort = shared.ReasoningEffort(effort)
		}
		if cfg.ResponseMIMEType == "application/json" && cfg.ResponseJsonSchema != nil {
			params.ResponseFormat = openai.ChatCompletionNewParamsResponseFormatUnion{
				OfJSONSchema: &shared.ResponseFormatJSONSchemaParam{
					JSONSchema: shared.ResponseFormatJSONSchemaJSONSchemaParam{
						Name:   "response",
						Schema: cfg.ResponseJsonSchema,
						Strict: openai.Bool(false),
					},
				},
			}
		} else if cfg.ResponseMIMEType == "application/json" {
			obj := shared.NewResponseFormatJSONObjectParam()
			params.ResponseFormat = openai.ChatCompletionNewParamsResponseFormatUnion{
				OfJSONObject: &obj,
			}
		}
		for _, t := range cfg.Tools {
			if t == nil {
				continue
			}
			for _, decl := range t.FunctionDeclarations {
				if decl == nil || decl.Name == "" {
					continue
				}
				params.Tools = append(params.Tools, openai.ChatCompletionFunctionTool(shared.FunctionDefinitionParam{
					Name:        decl.Name,
					Description: openai.String(decl.Description),
					Parameters:  shared.FunctionParameters(extractJSONSchema(decl)),
				}))
			}
		}
	}
	if req != nil {
		for _, c := range req.Contents {
			if c == nil || len(c.Parts) == 0 {
				continue
			}
			converted, err := encodeChatContent(att, c)
			if err != nil {
				return params, err
			}
			msgs = append(msgs, converted...)
		}
	}
	params.Messages = msgs
	return params, nil
}

func encodeChatContent(att *llmAttempt, c *genai.Content) ([]openai.ChatCompletionMessageParamUnion, error) {
	role := strings.ToLower(strings.TrimSpace(c.Role))
	if role == "model" || role == "assistant" {
		var textBuf, thoughtBuf strings.Builder
		var toolCalls []openai.ChatCompletionMessageToolCallUnionParam
		var firstCallID string
		for _, p := range c.Parts {
			if p == nil {
				continue
			}
			if p.FunctionCall != nil {
				if firstCallID == "" {
					firstCallID = p.FunctionCall.ID
				}
				argsBytes, err := json.Marshal(p.FunctionCall.Args)
				if err != nil || string(argsBytes) == "null" {
					argsBytes = []byte("{}")
				}
				toolCalls = append(toolCalls, openai.ChatCompletionMessageToolCallUnionParam{
					OfFunction: &openai.ChatCompletionMessageFunctionToolCallParam{
						ID: p.FunctionCall.ID,
						Function: openai.ChatCompletionMessageFunctionToolCallFunctionParam{
							Name:      p.FunctionCall.Name,
							Arguments: string(argsBytes),
						},
					},
				})
				continue
			}
			if p.Thought {
				thoughtBuf.WriteString(p.Text)
			} else if p.Text != "" {
				textBuf.WriteString(p.Text)
			}
		}
		reasoning := thoughtBuf.String()
		if reasoning == "" && firstCallID != "" && att != nil {
			reasoning = att.chatReasoning[firstCallID]
		}
		var msg openai.ChatCompletionAssistantMessageParam
		if textBuf.Len() > 0 {
			msg.Content.OfString = openai.String(textBuf.String())
		}
		if len(toolCalls) > 0 {
			msg.ToolCalls = toolCalls
		}
		if reasoning != "" {
			rawMsg := map[string]any{
				"role":              "assistant",
				"reasoning_content": reasoning,
			}
			if textBuf.Len() > 0 {
				rawMsg["content"] = textBuf.String()
			}
			if len(toolCalls) > 0 {
				rawMsg["tool_calls"] = toolCalls
			}
			encoded, err := json.Marshal(rawMsg)
			if err != nil {
				return nil, err
			}
			return []openai.ChatCompletionMessageParamUnion{
				param.Override[openai.ChatCompletionMessageParamUnion](json.RawMessage(encoded)),
			}, nil
		}
		return []openai.ChatCompletionMessageParamUnion{{OfAssistant: &msg}}, nil
	}

	// User or tool response turn.
	var out []openai.ChatCompletionMessageParamUnion
	var userParts []openai.ChatCompletionContentPartUnionParam
	flushUser := func() {
		if len(userParts) == 0 {
			return
		}
		allText := true
		for _, up := range userParts {
			if up.OfText == nil {
				allText = false
				break
			}
		}
		if allText {
			var sb strings.Builder
			for _, up := range userParts {
				if sb.Len() > 0 && up.OfText.Text != "" {
					sb.WriteString("\n")
				}
				sb.WriteString(up.OfText.Text)
			}
			out = append(out, openai.UserMessage(sb.String()))
		} else {
			out = append(out, openai.UserMessage(userParts))
		}
		userParts = nil
	}
	for _, p := range c.Parts {
		if p == nil {
			continue
		}
		if p.FunctionResponse != nil {
			flushUser()
			raw, err := json.Marshal(p.FunctionResponse.Response)
			if err != nil || string(raw) == "null" {
				raw = []byte("{}")
			}
			out = append(out, openai.ToolMessage(string(raw), p.FunctionResponse.ID))
			continue
		}
		if p.InlineData != nil {
			mime := p.InlineData.MIMEType
			if strings.HasPrefix(mime, "image/") {
				encoded := base64.StdEncoding.EncodeToString(p.InlineData.Data)
				userParts = append(userParts, openai.ImageContentPart(openai.ChatCompletionContentPartImageImageURLParam{
					URL: "data:" + mime + ";base64," + encoded,
				}))
				continue
			}
			if format, ok := audioFormatFromMIME(mime); ok {
				encoded := base64.StdEncoding.EncodeToString(p.InlineData.Data)
				userParts = append(userParts, openai.InputAudioContentPart(openai.ChatCompletionContentPartInputAudioInputAudioParam{
					Data:   encoded,
					Format: format,
				}))
				continue
			}
			return nil, harness.ErrModelAudioUnavailable
		}
		if p.Text != "" {
			userParts = append(userParts, openai.TextContentPart(p.Text))
		}
	}
	flushUser()
	return out, nil
}

func (l *thinLLM) generateChat(ctx context.Context, att *llmAttempt, req *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		params, err := l.buildChatParams(att, req, stream)
		if err != nil {
			yield(nil, err)
			return
		}
		opts := l.extraOptions()
		if !stream {
			resp, err := l.client.Chat.Completions.New(ctx, params, opts...)
			if err != nil {
				yield(nil, err)
				return
			}
			llmResp, err := l.chatCompletionToLLMResponse(att, resp)
			if err != nil {
				yield(nil, err)
				return
			}
			yield(llmResp, nil)
			return
		}

		s := l.client.Chat.Completions.NewStreaming(ctx, params, opts...)
		defer s.Close()

		var textBuf, thoughtBuf strings.Builder
		toolCalls := make(map[int]*accChatToolCall)
		var repeats streamRepeats
		var finishReason genai.FinishReason
		var finishSet bool
		var usage *genai.GenerateContentResponseUsageMetadata
		var sawAssistant, sawEmptyContent, sawRefusal bool

		for s.Next() {
			chunk := s.Current()
			if u := chatUsageToMetadata(chunk.Usage, chunk.JSON.Usage.Valid()); u != nil {
				usage = u
			}
			for _, choice := range chunk.Choices {
				if choice.Index != 0 {
					continue
				}
				d := choice.Delta
				if d.Role == "assistant" {
					sawAssistant = true
				}
				if rDelta := extractChatReasoningDelta(d.JSON.ExtraFields); rDelta != "" {
					att.progress()
					if err := repeats.reason(rDelta); err != nil {
						yield(nil, err)
						return
					}
					thoughtBuf.WriteString(rDelta)
					if !yield(&model.LLMResponse{
						Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: rDelta, Thought: true}}},
						Partial: true,
					}, nil) {
						return
					}
				}
				if d.Content != "" {
					att.progress()
					textBuf.WriteString(d.Content)
					if !yield(&model.LLMResponse{
						Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: d.Content}}},
						Partial: true,
					}, nil) {
						return
					}
				} else if d.JSON.Content.Valid() {
					sawEmptyContent = true
				}
				if d.Refusal != "" {
					att.progress()
					sawRefusal = true
				}
				for _, tc := range d.ToolCalls {
					att.progress()
					idx := int(tc.Index)
					acc := toolCalls[idx]
					if acc == nil {
						acc = &accChatToolCall{}
						toolCalls[idx] = acc
					}
					if tc.ID != "" {
						acc.id = tc.ID
					}
					if tc.Function.Name != "" {
						acc.name += tc.Function.Name
					}
					if tc.Function.Arguments != "" {
						if err := repeats.tool(idx, acc.id, tc.Function.Arguments); err != nil {
							yield(nil, err)
							return
						}
						acc.args.WriteString(tc.Function.Arguments)
					}
				}
				if choice.FinishReason != "" {
					normalized := normalizeFinishReason(choice.FinishReason)
					if finishSet && normalized != finishReason {
						finishReason = genai.FinishReasonOther
					} else {
						finishReason = normalized
						finishSet = true
					}
				}
			}
		}
		if err := s.Err(); err != nil {
			yield(nil, err)
			return
		}
		if err := repeats.finish(); err != nil {
			yield(nil, err)
			return
		}
		if !finishSet || finishReason == "" || finishReason == genai.FinishReasonUnspecified {
			yield(nil, ErrMissingTerminal)
			return
		}
		if sawRefusal && finishReason == genai.FinishReasonStop {
			finishReason = genai.FinishReasonSafety
		}

		content := &genai.Content{Role: genai.RoleModel}
		if thoughtBuf.Len() > 0 {
			content.Parts = append(content.Parts, &genai.Part{Text: thoughtBuf.String(), Thought: true})
		}
		if textBuf.Len() > 0 {
			content.Parts = append(content.Parts, &genai.Part{Text: textBuf.String()})
		}

		var rawCalls []rawToolCall
		if len(toolCalls) > 0 {
			indices := make([]int, 0, len(toolCalls))
			for idx := range toolCalls {
				indices = append(indices, idx)
			}
			slices.Sort(indices)
			for _, idx := range indices {
				acc := toolCalls[idx]
				part := &genai.Part{
					FunctionCall: &genai.FunctionCall{
						ID:   acc.id,
						Name: acc.name,
					},
				}
				content.Parts = append(content.Parts, part)
				rawCalls = append(rawCalls, rawToolCall{
					index: idx,
					id:    acc.id,
					name:  acc.name,
					raw:   acc.args.String(),
					part:  part,
				})
			}
		}

		// Handle explicit empty assistant turn cleanly: preserve only when
		// assistant role + empty content + stop + valid usage were observed.
		if len(content.Parts) == 0 && !sawRefusal {
			if !(sawAssistant && sawEmptyContent && finishReason == genai.FinishReasonStop && usage != nil && usage.TotalTokenCount > 0) {
				// Still allow empty text stop if server explicitly emitted finish_reason=stop
				// with no tool calls, or reject if missing usage when completely empty.
				if !sawEmptyContent || finishReason != genai.FinishReasonStop {
					yield(nil, harness.ErrModelResponseInvalid)
					return
				}
			}
		}

		finalResp := &model.LLMResponse{
			Content:       content,
			TurnComplete:  true,
			FinishReason:  finishReason,
			UsageMetadata: usage,
		}
		if thoughtBuf.Len() > 0 && len(rawCalls) > 0 {
			finalResp.CustomMetadata = map[string]any{ChatReasoningKey: thoughtBuf.String()}
		}
		if err := l.finalizeAndSeal(att, finalResp, rawCalls); err != nil {
			yield(nil, err)
			return
		}
		yield(finalResp, nil)
	}
}

func (l *thinLLM) chatCompletionToLLMResponse(att *llmAttempt, resp *openai.ChatCompletion) (*model.LLMResponse, error) {
	if resp == nil || len(resp.Choices) == 0 {
		return nil, ErrMissingTerminal
	}
	choice := resp.Choices[0]
	finish := normalizeFinishReason(choice.FinishReason)
	if finish == "" || finish == genai.FinishReasonUnspecified {
		return nil, ErrMissingTerminal
	}
	msg := choice.Message
	content := &genai.Content{Role: genai.RoleModel}
	if rText := extractChatReasoningDelta(msg.JSON.ExtraFields); rText != "" {
		content.Parts = append(content.Parts, &genai.Part{Text: rText, Thought: true})
	}
	if msg.Content != "" {
		content.Parts = append(content.Parts, &genai.Part{Text: msg.Content})
	}
	var rawCalls []rawToolCall
	for i, tc := range msg.ToolCalls {
		part := &genai.Part{
			FunctionCall: &genai.FunctionCall{
				ID:   tc.ID,
				Name: tc.Function.Name,
			},
		}
		content.Parts = append(content.Parts, part)
		rawCalls = append(rawCalls, rawToolCall{
			index: i,
			id:    tc.ID,
			name:  tc.Function.Name,
			raw:   tc.Function.Arguments,
			part:  part,
		})
	}
	llmResp := &model.LLMResponse{
		Content:       content,
		TurnComplete:  true,
		FinishReason:  finish,
		UsageMetadata: chatUsageToMetadata(resp.Usage, resp.JSON.Usage.Valid()),
	}
	if err := l.finalizeAndSeal(att, llmResp, rawCalls); err != nil {
		return nil, err
	}
	return llmResp, nil
}

func extractChatReasoningDelta(extra map[string]respjson.Field) string {
	for _, key := range []string{"reasoning_content", "reasoning"} {
		f, ok := extra[key]
		if !ok || f.Raw() == "" || f.Raw() == respjson.Null {
			continue
		}
		var s string
		if json.Unmarshal([]byte(f.Raw()), &s) == nil && s != "" {
			return s
		}
	}
	return ""
}

func chatUsageToMetadata(u openai.CompletionUsage, valid bool) *genai.GenerateContentResponseUsageMetadata {
	if !valid && u.TotalTokens == 0 && u.PromptTokens == 0 && u.CompletionTokens == 0 {
		return nil
	}
	if u.TotalTokens < 0 || u.PromptTokens < 0 || u.CompletionTokens < 0 ||
		u.TotalTokens > math.MaxInt32 || u.PromptTokens > math.MaxInt32 || u.CompletionTokens > math.MaxInt32 {
		return nil
	}
	reasoning := u.CompletionTokensDetails.ReasoningTokens
	if reasoning < 0 || reasoning > u.CompletionTokens {
		reasoning = 0
	}
	cached := u.PromptTokensDetails.CachedTokens
	if cached == 0 {
		if f, ok := u.JSON.ExtraFields["prompt_cache_hit_tokens"]; ok && f.Raw() != "" && f.Raw() != respjson.Null {
			var dsCached int64
			if json.Unmarshal([]byte(f.Raw()), &dsCached) == nil && dsCached > 0 {
				cached = dsCached
			}
		}
	}
	if cached < 0 || cached > u.PromptTokens {
		cached = 0
	}
	// ADK's output.go computes OutputTokens = CandidatesTokenCount + ThoughtsTokenCount.
	candidates := u.CompletionTokens - reasoning
	total := u.TotalTokens
	if total == 0 {
		total = u.PromptTokens + u.CompletionTokens
	}
	return &genai.GenerateContentResponseUsageMetadata{
		PromptTokenCount:        int32(u.PromptTokens),
		CandidatesTokenCount:    int32(candidates),
		ThoughtsTokenCount:      int32(reasoning),
		CachedContentTokenCount: int32(cached),
		TotalTokenCount:         int32(total),
	}
}
