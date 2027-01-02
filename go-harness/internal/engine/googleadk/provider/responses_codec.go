package provider

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"iter"
	"math"
	"net/http"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	openai "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/packages/param"
	"github.com/openai/openai-go/v3/responses"
	"github.com/openai/openai-go/v3/shared"
	"github.com/tidwall/gjson"
	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

func (l *thinLLM) buildResponsesParams(att *llmAttempt, req *model.LLMRequest) (responses.ResponseNewParams, error) {
	modelName := l.modelName
	if req != nil && req.Model != "" {
		modelName = req.Model
	}
	params := responses.ResponseNewParams{
		Model:   shared.ResponsesModel(modelName),
		Store:   openai.Bool(false),
		Include: []responses.ResponseIncludable{responses.ResponseIncludableReasoningEncryptedContent},
	}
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
				params.Instructions = openai.String(sys.String())
			}
		}
		if cfg.MaxOutputTokens > 0 {
			params.MaxOutputTokens = openai.Int(int64(cfg.MaxOutputTokens))
		}
		if cfg.Temperature != nil {
			params.Temperature = openai.Float(float64(*cfg.Temperature))
		}
		if cfg.TopP != nil {
			params.TopP = openai.Float(float64(*cfg.TopP))
		}
		effort := thinkingEffortFromConfig(cfg)
		if effort != "" {
			params.Reasoning.Effort = shared.ReasoningEffort(effort)
		}
		if l.thinkingActive || (effort != "" && effort != "none") {
			params.Reasoning.Summary = shared.ReasoningSummaryAuto
		}
		if cfg.ResponseMIMEType == "application/json" && cfg.ResponseJsonSchema != nil {
			if m, ok := toSchemaMap(cfg.ResponseJsonSchema); ok {
				params.Text.Format = responses.ResponseFormatTextConfigUnionParam{
					OfJSONSchema: &responses.ResponseFormatTextJSONSchemaConfigParam{
						Name:   "response",
						Schema: m,
						Strict: openai.Bool(false),
					},
				}
			}
		} else if cfg.ResponseMIMEType == "application/json" {
			obj := shared.NewResponseFormatJSONObjectParam()
			params.Text.Format = responses.ResponseFormatTextConfigUnionParam{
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
				params.Tools = append(params.Tools, responses.ToolUnionParam{
					OfFunction: &responses.FunctionToolParam{
						Name:        decl.Name,
						Description: openai.String(decl.Description),
						Parameters:  extractJSONSchema(decl),
						Strict:      openai.Bool(false),
					},
				})
			}
		}
	}
	if l.imageGeneration {
		params.Tools = append(params.Tools, responsesImageToolParam(l.base.String()))
	}

	var input responses.ResponseInputParam
	if req != nil {
		for idx, c := range req.Contents {
			if c == nil || len(c.Parts) == 0 {
				continue
			}
			items, err := encodeResponsesContent(att, idx, c)
			if err != nil {
				return params, err
			}
			input = append(input, items...)
		}
	}
	params.Input = responses.ResponseNewParamsInputUnion{OfInputItemList: input}
	return params, nil
}

func encodeResponsesContent(att *llmAttempt, idx int, c *genai.Content) ([]responses.ResponseInputItemUnionParam, error) {
	role := strings.ToLower(strings.TrimSpace(c.Role))
	if role == "model" || role == "assistant" {
		var out []responses.ResponseInputItemUnionParam
		// Replay verified text-turn encrypted reasoning items before assistant output.
		if att != nil {
			for _, raw := range att.history.turnReasoning[idx] {
				if gjson.GetBytes(raw, "type").String() == "reasoning" {
					out = append(out, param.Override[responses.ResponseInputItemUnionParam](json.RawMessage(raw)))
				}
			}
		}
		var textBuf strings.Builder
		flushAssistantText := func() {
			if textBuf.Len() == 0 {
				return
			}
			out = append(out, responses.ResponseInputItemUnionParam{
				OfMessage: &responses.EasyInputMessageParam{
					Role:    responses.EasyInputMessageRoleAssistant,
					Content: responses.EasyInputMessageContentUnionParam{OfString: openai.String(textBuf.String())},
				},
			})
			textBuf.Reset()
		}
		for _, p := range c.Parts {
			if p == nil {
				continue
			}
			if p.FunctionCall != nil {
				flushAssistantText()
				argsBytes, err := json.Marshal(p.FunctionCall.Args)
				if err != nil || string(argsBytes) == "null" {
					argsBytes = []byte("{}")
				}
				fcParam := &responses.ResponseFunctionToolCallParam{
					CallID:    p.FunctionCall.ID,
					Name:      p.FunctionCall.Name,
					Arguments: string(argsBytes),
				}
				if att != nil {
					if b, ok := att.history.allowed[p.FunctionCall.ID]; ok {
						delete(att.history.allowed, p.FunctionCall.ID)
						if b.ItemID != "" {
							fcParam.ID = openai.String(b.ItemID)
						}
						for _, raw := range b.Reasoning {
							if gjson.GetBytes(raw, "type").String() == "reasoning" {
								out = append(out, param.Override[responses.ResponseInputItemUnionParam](json.RawMessage(raw)))
							}
						}
					}
				}
				out = append(out, responses.ResponseInputItemUnionParam{OfFunctionCall: fcParam})
				continue
			}
			if !p.Thought && p.Text != "" {
				textBuf.WriteString(p.Text)
			}
		}
		flushAssistantText()
		return out, nil
	}

	// User or function_call_output turn.
	var out []responses.ResponseInputItemUnionParam
	var contentList responses.ResponseInputMessageContentListParam
	flushUser := func() {
		if len(contentList) == 0 {
			return
		}
		if len(contentList) == 1 && contentList[0].OfInputText != nil {
			out = append(out, responses.ResponseInputItemUnionParam{
				OfMessage: &responses.EasyInputMessageParam{
					Role:    responses.EasyInputMessageRoleUser,
					Content: responses.EasyInputMessageContentUnionParam{OfString: openai.String(contentList[0].OfInputText.Text)},
				},
			})
		} else {
			out = append(out, responses.ResponseInputItemUnionParam{
				OfMessage: &responses.EasyInputMessageParam{
					Role:    responses.EasyInputMessageRoleUser,
					Content: responses.EasyInputMessageContentUnionParam{OfInputItemContentList: contentList},
				},
			})
		}
		contentList = nil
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
			out = append(out, responses.ResponseInputItemUnionParam{
				OfFunctionCallOutput: &responses.ResponseInputItemFunctionCallOutputParam{
					CallID: openai.String(p.FunctionResponse.ID),
					Output: responses.ResponseInputItemFunctionCallOutputOutputUnionParam{OfString: openai.String(string(raw))},
				},
			})
			continue
		}
		if p.InlineData != nil {
			mime := p.InlineData.MIMEType
			if isAudioMIME(mime) {
				return nil, harness.ErrModelAudioUnavailable
			}
			if strings.HasPrefix(mime, "image/") {
				encoded := base64.StdEncoding.EncodeToString(p.InlineData.Data)
				contentList = append(contentList, responses.ResponseInputContentUnionParam{
					OfInputImage: &responses.ResponseInputImageParam{
						Detail:   responses.ResponseInputImageDetailAuto,
						ImageURL: openai.String("data:" + mime + ";base64," + encoded),
					},
				})
				continue
			}
			return nil, invalid("unsupported inline media for Responses API")
		}
		if p.Text != "" {
			contentList = append(contentList, responses.ResponseInputContentUnionParam{
				OfInputText: &responses.ResponseInputTextParam{Text: p.Text},
			})
		}
	}
	flushUser()
	return out, nil
}

func (l *thinLLM) generateResponses(ctx context.Context, att *llmAttempt, req *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		params, err := l.buildResponsesParams(att, req)
		if err != nil {
			yield(nil, err)
			return
		}
		opts := l.extraOptions()
		if !stream {
			resp, err := l.client.Responses.New(ctx, params, opts...)
			if err != nil {
				yield(nil, err)
				return
			}
			llmResp, err := l.responsesResultToLLMResponse(att, resp, nil)
			if err != nil {
				yield(nil, err)
				return
			}
			yield(llmResp, nil)
			return
		}

		s := l.client.Responses.NewStreaming(ctx, params, opts...)
		defer s.Close()

		argsDone := make(map[string]string)
		callIndices := make(map[string]int)
		var repeats streamRepeats
		var completed *responses.Response
		var incomplete *responses.Response
		var streamedReasoning strings.Builder

		for s.Next() {
			e := s.Current()
			switch e.Type {
			case "response.output_text.delta":
				if delta := e.AsResponseOutputTextDelta().Delta; delta != "" {
					att.progress()
					if !yield(&model.LLMResponse{
						Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: delta}}},
						Partial: true,
					}, nil) {
						return
					}
				}
			case "response.reasoning_summary_text.delta":
				if delta := e.AsResponseReasoningSummaryTextDelta().Delta; delta != "" {
					att.progress()
					if err := repeats.reason(delta); err != nil {
						yield(nil, err)
						return
					}
					streamedReasoning.WriteString(delta)
					if !yield(&model.LLMResponse{
						Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: delta, Thought: true}}},
						Partial: true,
					}, nil) {
						return
					}
				}
			case "response.reasoning_text.delta":
				if delta := e.AsResponseReasoningTextDelta().Delta; delta != "" {
					att.progress()
					if err := repeats.reason(delta); err != nil {
						yield(nil, err)
						return
					}
					streamedReasoning.WriteString(delta)
					if !yield(&model.LLMResponse{
						Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: delta, Thought: true}}},
						Partial: true,
					}, nil) {
						return
					}
				}
			case "response.function_call_arguments.delta":
				att.progress()
				ev := e.AsResponseFunctionCallArgumentsDelta()
				if ev.Delta != "" {
					idx, ok := callIndices[ev.ItemID]
					if !ok {
						idx = len(callIndices)
						callIndices[ev.ItemID] = idx
					}
					if err := repeats.tool(idx, ev.ItemID, ev.Delta); err != nil {
						yield(nil, err)
						return
					}
				}
			case "response.function_call_arguments.done":
				ev := e.AsResponseFunctionCallArgumentsDone()
				if ev.Arguments != "" {
					if !validObject(normalizeToolArgs(ev.Arguments), true) {
						yield(nil, ErrInvalidToolCall)
						return
					}
					if ev.ItemID != "" {
						argsDone[ev.ItemID] = ev.Arguments
					}
				}
			case "response.failed":
				ev := e.AsResponseFailed()
				yield(nil, classifyResponsesError(string(ev.Response.Error.Code), ev.Response.Error.Message))
				return
			case "error":
				ev := e.AsError()
				yield(nil, classifyResponsesError(ev.Code, ev.Message))
				return
			case "response.incomplete":
				r := e.AsResponseIncomplete().Response
				incomplete = &r
			case "response.completed":
				if completed != nil {
					yield(nil, ErrInvalidToolCall)
					return
				}
				r := e.AsResponseCompleted().Response
				completed = &r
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
		finalResult := completed
		if finalResult == nil {
			finalResult = incomplete
		}
		if finalResult == nil {
			yield(nil, ErrMissingTerminal)
			return
		}
		llmResp, err := l.responsesResultToLLMResponse(att, finalResult, argsDone)
		if err != nil {
			yield(nil, err)
			return
		}
		// If reasoning was streamed via summary deltas and not repeated in final output,
		// avoid duplicating; output.go handles delta/final reconciliation cleanly.
		_ = streamedReasoning
		yield(llmResp, nil)
	}
}

func (l *thinLLM) responsesResultToLLMResponse(att *llmAttempt, r *responses.Response, argsDone map[string]string) (*model.LLMResponse, error) {
	if r == nil {
		return nil, ErrMissingTerminal
	}
	if r.Status == responses.ResponseStatusFailed {
		return nil, classifyResponsesError(string(r.Error.Code), r.Error.Message)
	}
	finish := genai.FinishReasonStop
	switch r.Status {
	case responses.ResponseStatusCompleted:
		finish = genai.FinishReasonStop
	case responses.ResponseStatusIncomplete:
		switch r.IncompleteDetails.Reason {
		case "max_output_tokens":
			finish = genai.FinishReasonMaxTokens
		case "content_filter":
			finish = genai.FinishReasonSafety
		default:
			finish = genai.FinishReasonOther
		}
	default:
		if r.Status != "" {
			return nil, ErrMissingTerminal
		}
	}

	content := &genai.Content{Role: genai.RoleModel}
	var rawCalls []rawToolCall
	var bindings []binding
	var pendingReasoning []json.RawMessage
	var turnReasoning []json.RawMessage
	var imgLimit modelImageLimit

	for _, item := range r.Output {
		switch item.Type {
		case "image_generation_call":
			if !l.imageGeneration {
				continue
			}
			part, err := decodeResponsesImageCall(item, &imgLimit)
			if err != nil {
				return nil, err
			}
			content.Parts = append(content.Parts, part)
		case "reasoning":
			rs := item.AsReasoning()
			if rs.EncryptedContent != "" {
				pendingReasoning = append(pendingReasoning, json.RawMessage(item.RawJSON()))
			}
			for _, s := range rs.Summary {
				if s.Text != "" {
					content.Parts = append(content.Parts, &genai.Part{Text: s.Text, Thought: true})
				}
			}
		case "message":
			if len(pendingReasoning) > 0 {
				turnReasoning = append(turnReasoning, pendingReasoning...)
				pendingReasoning = nil
			}
			msg := item.AsMessage()
			for _, part := range msg.Content {
				switch part.Type {
				case "output_text":
					if part.Text != "" {
						content.Parts = append(content.Parts, &genai.Part{Text: part.Text})
					}
				case "refusal":
					finish = genai.FinishReasonSafety
				}
			}
		case "function_call":
			if item.Status != "" && item.Status != "completed" {
				return nil, ErrInvalidToolCall
			}
			rawArgs := extractResponsesToolArgs(item, argsDone)
			part := &genai.Part{
				FunctionCall: &genai.FunctionCall{
					ID:   item.CallID,
					Name: item.Name,
				},
			}
			content.Parts = append(content.Parts, part)
			rawCalls = append(rawCalls, rawToolCall{
				index: len(rawCalls),
				id:    item.CallID,
				name:  item.Name,
				raw:   rawArgs,
				part:  part,
			})
			bindings = append(bindings, binding{
				CallID:    item.CallID,
				ItemID:    item.ID,
				Reasoning: pendingReasoning,
			})
			pendingReasoning = nil
		}
	}
	if len(pendingReasoning) > 0 {
		turnReasoning = append(turnReasoning, pendingReasoning...)
	}

	llmResp := &model.LLMResponse{
		Content:       content,
		TurnComplete:  true,
		FinishReason:  finish,
		UsageMetadata: responsesUsageToMetadata(r.Usage),
	}
	if err := l.finalizeAndSeal(att, llmResp, rawCalls); err != nil {
		return nil, err
	}
	if att != nil && (len(bindings) > 0 || len(turnReasoning) > 0) {
		if err := att.history.saveAll(llmResp, bindings, turnReasoning); err != nil {
			return nil, err
		}
	}
	return llmResp, nil
}

func extractResponsesToolArgs(item responses.ResponseOutputItemUnion, argsDone map[string]string) string {
	if item.Arguments.OfString != "" {
		return item.Arguments.OfString
	}
	if raw := gjson.Get(item.RawJSON(), "arguments"); raw.Exists() {
		if raw.Type == gjson.String {
			if raw.Str != "" {
				return raw.Str
			}
		} else if raw.Type == gjson.JSON && strings.HasPrefix(strings.TrimSpace(raw.Raw), "{") {
			return raw.Raw
		}
	}
	if argsDone != nil {
		if v := argsDone[item.ID]; v != "" {
			return v
		}
		if v := argsDone[item.CallID]; v != "" {
			return v
		}
	}
	return ""
}

func classifyResponsesError(code, message string) error {
	lc := strings.ToLower(strings.TrimSpace(code))
	lm := strings.ToLower(strings.TrimSpace(message))
	switch {
	case lc == "context_length_exceeded" || overflowMessage(lm):
		return &httpFailure{status: http.StatusBadRequest, cause: harness.ErrContextLimit, window: rejectedSize(lm)}
	case lc == "rate_limit_exceeded" || strings.Contains(lc, "rate_limit"):
		return &httpFailure{status: http.StatusTooManyRequests, cause: harness.ErrModelRateLimited}
	case lc == "server_error" || lc == "service_unavailable" || lc == "overloaded":
		return &httpFailure{status: http.StatusServiceUnavailable, cause: harness.ErrModelUnavailable}
	default:
		return &httpFailure{status: http.StatusBadGateway, cause: harness.ErrModelUnavailable}
	}
}

func responsesUsageToMetadata(u responses.ResponseUsage) *genai.GenerateContentResponseUsageMetadata {
	if u.TotalTokens == 0 && u.InputTokens == 0 && u.OutputTokens == 0 {
		return nil
	}
	if u.TotalTokens < 0 || u.InputTokens < 0 || u.OutputTokens < 0 ||
		u.TotalTokens > math.MaxInt32 || u.InputTokens > math.MaxInt32 || u.OutputTokens > math.MaxInt32 {
		return nil
	}
	reasoning := u.OutputTokensDetails.ReasoningTokens
	if reasoning < 0 || reasoning > u.OutputTokens {
		reasoning = 0
	}
	cached := u.InputTokensDetails.CachedTokens
	if cached < 0 || cached > u.InputTokens {
		cached = 0
	}
	candidates := u.OutputTokens - reasoning
	total := u.TotalTokens
	if total == 0 {
		total = u.InputTokens + u.OutputTokens
	}
	return &genai.GenerateContentResponseUsageMetadata{
		PromptTokenCount:        int32(u.InputTokens),
		CandidatesTokenCount:    int32(candidates),
		ThoughtsTokenCount:      int32(reasoning),
		CachedContentTokenCount: int32(cached),
		TotalTokenCount:         int32(total),
	}
}
