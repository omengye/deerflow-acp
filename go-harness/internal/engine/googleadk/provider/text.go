package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/openai/openai-go/v3/option"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/model/openaimodel"
	"google.golang.org/genai"
)

// Text is an isolated model for a single system instruction and user input.
// It has neither an agent nor access to any session or tools. The caller
// owns the timeout, reservation, settlement, and any subsequent attempt.
type Text struct {
	llm  model.LLM
	chat bool
}

type textAttemptKey struct{}

type TextRequest struct {
	System          string
	User            string
	MaxOutputTokens int
	JSONSchema      any
}

// AccountingInput preserves the existing host digest and input cost across
// upgrades. This is a ledger format only. ADK builds the actual request.
func (in TextRequest) AccountingInput() ([]byte, error) {
	return json.Marshal([2]struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	}{{"system", in.System}, {"user", in.User}})
}

type TextResult struct {
	Text   string
	Finish genai.FinishReason
	Usage  *harness.Usage
}

func NewText(ctx context.Context, route harness.ModelRoute) (*Text, error) {
	return newText(ctx, route, harness.ThinkingConfig{})
}

// NewReviewText requests no reasoning only where the host explicitly
// configured a supported switch. The model receives no tools or history.
func NewReviewText(ctx context.Context, route harness.ModelRoute, thinking harness.ThinkingConfig) (*Text, error) {
	return newText(ctx, route, thinking)
}

func newText(ctx context.Context, route harness.ModelRoute, disable harness.ThinkingConfig) (*Text, error) {
	cfg, legacy, err := routeClient(ctx, route)
	if err != nil {
		return nil, err
	}
	if _, err := prepareClient(cfg); err != nil {
		return nil, err
	}
	policy, err := streamTimeouts()
	if err != nil {
		return nil, err
	}
	switch disable.Parameter {
	case "enable_thinking":
		cfg.Options = append(cfg.Options, option.WithJSONSet("enable_thinking", false))
	case "thinking_type":
		cfg.Options = append(cfg.Options, option.WithJSONSet("thinking.type", "disabled"))
	case "reasoning_effort":
		field := "reasoning_effort"
		if cfg.API == openaimodel.APIResponses {
			field = "reasoning.effort"
		}
		cfg.Options = append(cfg.Options, option.WithJSONSet(field, "none"))
	}
	cfg.Options = append(cfg.Options, option.WithMiddleware(func(r *http.Request, next option.MiddlewareNext) (*http.Response, error) {
		r.Header.Set("Accept", "text/event-stream")
		if legacy {
			if err := chatFields(r, true, false); err != nil {
				return nil, err
			}
		}
		capture, ok := r.Context().Value(textAttemptKey{}).(*attempt)
		if !ok {
			return nil, errContext
		}
		return capture.dispatch(r, next, policy)
	}))
	llm, err := openaimodel.NewModel(ctx, route.Model, cfg)
	if err != nil {
		return nil, err
	}
	return &Text{llm: llm, chat: cfg.API == openaimodel.APIChatCompletions}, nil
}

// Generate consumes the entire official stream, including trailing usage.
// The final non-partial ADK response contains the consolidated answer.
// A tool request is never executable, even via an unexpected provider reply.
func (t *Text) Generate(ctx context.Context, in TextRequest) (TextResult, error) {
	return t.generate(ctx, in, nil)
}

func (t *Text) generate(ctx context.Context, in TextRequest, observation *Observation) (TextResult, error) {
	var result TextResult
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if in.MaxOutputTokens <= 0 || in.MaxOutputTokens > 1<<30 || strings.TrimSpace(in.User) == "" {
		return result, invalid("invalid auxiliary text request")
	}
	cfg := &genai.GenerateContentConfig{MaxOutputTokens: int32(in.MaxOutputTokens)}
	if in.System != "" {
		cfg.SystemInstruction = genai.NewContentFromText(in.System, genai.RoleUser)
	}
	if in.JSONSchema != nil {
		cfg.ResponseMIMEType = "application/json"
		cfg.ResponseJsonSchema = in.JSONSchema
	}
	req := &model.LLMRequest{Model: t.llm.Name(), Contents: []*genai.Content{genai.NewContentFromText(in.User, genai.RoleUser)}, Config: cfg}
	capture := &attempt{stream: true}
	ctx = context.WithValue(ctx, textAttemptKey{}, capture)
	for r, err := range t.llm.GenerateContent(ctx, req, true) {
		if observation != nil {
			observation.Progress(r)
		}
		if cause := ctx.Err(); cause != nil {
			return result, cause
		}
		if err != nil {
			return result, capture.failure(err)
		}
		if r == nil || r.Partial {
			if r != nil && capture.watch != nil {
				capture.watch.progress()
			}
			continue
		}
		if r.ErrorCode != "" || r.Interrupted {
			return result, harness.ErrModelResponseInvalid
		}
		if !r.TurnComplete || r.FinishReason == "" || r.FinishReason == genai.FinishReasonUnspecified || result.Finish != "" {
			return result, ErrMissingTerminal
		}
		result.Finish = r.FinishReason
		if t.chat && result.Finish == genai.FinishReasonOther {
			result.Finish = capture.chatFinish()
		}
		result.Usage = modelUsage(r.UsageMetadata)
		if r.Content != nil {
			var text strings.Builder
			for _, part := range r.Content.Parts {
				if part == nil {
					continue
				}
				if part.FunctionCall != nil || part.FunctionResponse != nil {
					return result, ErrInvalidToolCall
				}
				if !part.Thought {
					text.WriteString(part.Text)
				}
			}
			result.Text = text.String()
		}
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if result.Finish == "" {
		return result, ErrMissingTerminal
	}
	return result, nil
}
