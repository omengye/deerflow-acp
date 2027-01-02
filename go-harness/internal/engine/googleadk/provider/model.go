package provider

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/network"
	openai "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model/openaimodel"
	"google.golang.org/genai"
)

// Model installs the official ADK connector and policy callbacks. Set any
// per-run allowance or deadline on a.GenerateContentConfig before this call.
func Model(ctx context.Context, route harness.ModelRoute, a *llmagent.Config) error {
	return ModelWithTuning(ctx, route, a, harness.Session{}, harness.ThinkingConfig{}, nil)
}

// ModelWithTuning validates the selected model's explicit capabilities. The
// host supplies the catalog entry for the session alias, which can differ
// from the provider's wire model name.
func ModelWithTuning(ctx context.Context, route harness.ModelRoute, a *llmagent.Config, sess harness.Session, thinking harness.ThinkingConfig, efforts []string, metrics ...*Metrics) error {
	if a == nil {
		return invalid("missing agent")
	}
	if a.GenerateContentConfig != nil {
		if err := (harness.ModelOutputLimits{MaxOutputTokens: int(a.GenerateContentConfig.MaxOutputTokens)}).Validate(); err != nil {
			return err
		}
	}
	spec, err := routeSpec(ctx, route)
	if err != nil {
		return err
	}
	if err := tuneSpec(&spec, a, route.Provider, sess, thinking, efforts); err != nil {
		return err
	}
	if len(metrics) > 0 {
		spec.metrics = metrics[0]
	}
	llm, err := newThinLLM(spec)
	if err != nil {
		return err
	}
	llm.bindAgent(a)
	a.Model = llm
	return nil
}

func routeSpec(ctx context.Context, route harness.ModelRoute) (llmSpec, error) {
	if err := ctx.Err(); err != nil {
		return llmSpec{}, err
	}
	if strings.TrimSpace(route.Model) == "" {
		return llmSpec{}, invalid("missing model")
	}
	if err := harness.ValidateModelAPIOptions(route.Provider, route.API, route.OutputTokenParameter); err != nil {
		return llmSpec{}, err
	}
	api, err := harness.ResolveModelAPI(route.Provider, route.API)
	if err != nil {
		return llmSpec{}, err
	}
	param, err := harness.ResolveOutputTokenParameter(route.Provider, route.BaseURL, route.OutputTokenParameter)
	if err != nil {
		return llmSpec{}, err
	}
	client, err := network.NewClient(route.Network, "", true)
	if err != nil {
		return llmSpec{}, err
	}
	if route.BaseURL == "" {
		route.BaseURL = "https://api.openai.com/v1"
	}
	if strings.ContainsAny(route.APIKey, "\r\n\x00") {
		return llmSpec{}, invalid("invalid model credentials")
	}
	return llmSpec{
		modelName:  route.Model,
		apiKey:     route.APIKey,
		baseURL:    route.BaseURL,
		httpClient: client,
		responses:  api == harness.ModelAPIResponses,
		legacy:     api == harness.ModelAPIChatCompletions && param == harness.OutputTokensLegacy,
	}, nil
}

func tuneSpec(spec *llmSpec, a *llmagent.Config, provider string, sess harness.Session, thinking harness.ThinkingConfig, efforts []string) error {
	if err := harness.ValidateReasoningEfforts(provider, efforts); err != nil {
		return fmt.Errorf("%w: %v", harness.ErrInvalidInput, err)
	}
	if err := thinking.Validate(provider, efforts); err != nil {
		return fmt.Errorf("%w: %v", harness.ErrInvalidInput, err)
	}
	mode, effort := sess.ThinkingMode, sess.ReasoningEffort
	if err := thinking.ValidateSelection(mode, effort); err != nil {
		return fmt.Errorf("%w: %v", harness.ErrInvalidInput, err)
	}
	if !harness.ReasoningEffortAllowed(efforts, effort) {
		return invalid("reasoning effort is not configured for this model")
	}
	setExtra := func(k string, v any) {
		if spec.extraJSON == nil {
			spec.extraJSON = make(map[string]any)
		}
		spec.extraJSON[k] = v
	}
	if mode == "on" || mode == "off" {
		enabled := mode == "on"
		spec.thinkingActive = enabled
		switch thinking.Parameter {
		case "enable_thinking":
			setExtra("enable_thinking", enabled)
		case "thinking_type":
			kind := "disabled"
			if enabled {
				kind = "enabled"
			}
			setExtra("thinking.type", kind)
		case "reasoning_effort":
			if !enabled {
				effort = "none"
			}
		}
	}
	if effort == "" || effort == "default" {
		return nil
	}
	if effort != "none" {
		spec.thinkingActive = true
	}
	if effort == "xhigh" || effort == "max" {
		field := "reasoning_effort"
		if spec.responses {
			field = "reasoning.effort"
		}
		setExtra(field, effort)
		return nil
	}
	var config genai.GenerateContentConfig
	if a.GenerateContentConfig != nil {
		config = *a.GenerateContentConfig
	}
	tc := &genai.ThinkingConfig{}
	if config.ThinkingConfig != nil {
		tc.IncludeThoughts = config.ThinkingConfig.IncludeThoughts
	}
	if effort == "none" {
		tc.ThinkingBudget = new(int32)
	} else {
		tc.ThinkingLevel = genai.ThinkingLevel(strings.ToUpper(effort))
	}
	config.ThinkingConfig = tc
	a.GenerateContentConfig = &config
	return nil
}

// routeClient is shared by agents and isolated text-only model calls.
func routeClient(ctx context.Context, route harness.ModelRoute) (*openaimodel.ClientConfig, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if strings.TrimSpace(route.Model) == "" {
		return nil, false, invalid("missing model")
	}
	if err := harness.ValidateModelAPIOptions(route.Provider, route.API, route.OutputTokenParameter); err != nil {
		return nil, false, err
	}
	api, err := harness.ResolveModelAPI(route.Provider, route.API)
	if err != nil {
		return nil, false, err
	}
	param, err := harness.ResolveOutputTokenParameter(route.Provider, route.BaseURL, route.OutputTokenParameter)
	if err != nil {
		return nil, false, err
	}
	client, err := network.NewClient(route.Network, "", true)
	if err != nil {
		return nil, false, err
	}
	if route.BaseURL == "" {
		route.BaseURL = "https://api.openai.com/v1"
	}
	if strings.ContainsAny(route.APIKey, "\r\n\x00") {
		return nil, false, invalid("invalid model credentials")
	}
	cfg := &openaimodel.ClientConfig{API: openaimodel.API(api), BaseURL: route.BaseURL, APIKey: route.APIKey, HTTPClient: client}
	// openai.NewClient inherits OPENAI_* including arbitrary headers, even
	// for local and keyless routes. Only send host-selected credentials.
	cfg.Options = []option.RequestOption{option.WithAPIKey(route.APIKey), option.WithAdminAPIKey(""), option.WithMiddleware(func(r *http.Request, next option.MiddlewareNext) (*http.Response, error) {
		r.Header = make(http.Header)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json")
		if route.APIKey != "" {
			r.Header.Set("Authorization", "Bearer "+route.APIKey)
		}
		return next(r)
	})}
	legacy := api == harness.ModelAPIChatCompletions && param == harness.OutputTokensLegacy
	return cfg, legacy, nil
}

// ADK emits only max_completion_tokens. Move its final, possibly reduced,
// per-call allowance to the field configured for a legacy gateway.
func chatFields(r *http.Request, legacy, audio bool) error {
	body, err := io.ReadAll(r.Body)
	r.Body.Close()
	if err != nil {
		return err
	}
	if limit := gjson.GetBytes(body, "max_completion_tokens"); legacy && limit.Exists() {
		body, err = sjson.SetBytes(body, "max_tokens", limit.Int())
		if err != nil {
			return err
		}
		body, err = sjson.DeleteBytes(body, "max_completion_tokens")
		if err != nil {
			return err
		}
	}
	if audio {
		body, err = audioFields(body)
		if err != nil {
			return err
		}
	}
	setBody(r, body)
	return nil
}

func setBody(r *http.Request, body []byte) {
	r.ContentLength = int64(len(body))
	r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	r.Body, _ = r.GetBody()
}

// Errors from the SDK may contain headers, URLs, model input or server text.
// Retain only known categories, never an untrusted response body.
type httpFailure struct {
	status int
	cause  error
	window int64
}

func (e *httpFailure) Error() string       { return fmt.Sprintf("model provider returned HTTP %d", e.status) }
func (e *httpFailure) Unwrap() error       { return e.cause }
func (e *httpFailure) HTTPStatusCode() int { return e.status }

// ContextRejected accepts only an explicit HTTP rejection. A local estimate,
// partial stream, joined cleanup error or a tool returning the same sentinel
// is insufficient evidence to start another invocation.
func ContextRejected(err error) bool {
	for err != nil {
		if rejected, ok := err.(*httpFailure); ok {
			return rejected.cause == harness.ErrContextLimit
		}
		err = errors.Unwrap(err)
	}
	return false
}

// OnlyModelFailure excludes joined host failures, including persistence or
// cleanup errors, from the private role's ordinary-failure result path.
func OnlyModelFailure(err error) bool {
	switch e := err.(type) {
	case *httpFailure:
		return true
	case interface{ Unwrap() []error }:
		children := e.Unwrap()
		for _, child := range children {
			if !OnlyModelFailure(child) {
				return false
			}
		}
		return len(children) > 0
	case interface{ Unwrap() error }:
		return OnlyModelFailure(e.Unwrap())
	}
	return err == harness.ErrModelUnavailable || err == harness.ErrModelRateLimited || err == harness.ErrModelResponseInvalid
}

// transientModelError wraps transient network/HTTP2/EOF transport drops so
// callers (including skill review and permission review) can detect Temporary()
// and io.ErrUnexpectedEOF while keeping raw transport details out of errors.
type transientModelError struct {
	cause   error
	timeout bool
	eof     bool
}

func (e *transientModelError) Error() string   { return harness.ErrModelUnavailable.Error() }
func (e *transientModelError) Unwrap() error   { return e.cause }
func (e *transientModelError) Timeout() bool   { return e.timeout }
func (e *transientModelError) Temporary() bool { return true }
func (e *transientModelError) Is(target error) bool {
	return target == harness.ErrModelUnavailable || (e.eof && target == io.ErrUnexpectedEOF)
}

func modelError(err error, rawBody ...[]byte) error {
	if err == nil {
		return nil
	}
	var stop harness.ModelStreamStop
	var existing *httpFailure
	var transient *transientModelError
	var api *openai.Error
	var transport net.Error
	switch {
	case errors.As(err, &stop):
		return stop
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	case errors.As(err, &existing):
		return existing
	case errors.As(err, &transient):
		return transient
	case errors.As(err, &api):
		result := &httpFailure{status: api.StatusCode}
		switch api.StatusCode {
		case http.StatusTooManyRequests:
			result.cause = harness.ErrModelRateLimited
		case 500, 502, 503, 504, 529:
			result.cause = harness.ErrModelUnavailable
		case 400, 413:
			message := strings.ToLower(strings.TrimSpace(api.Message))
			rawText := ""
			if len(rawBody) > 0 && len(rawBody[0]) > 0 {
				rawText = strings.ToLower(string(rawBody[0]))
			} else if api.RawJSON() != "" {
				rawText = strings.ToLower(api.RawJSON())
			}
			combined := message
			if rawText != "" && !strings.Contains(combined, rawText) {
				combined = combined + "\n" + rawText
			}
			if api.Code == "context_length_exceeded" || overflowMessage(combined) {
				result.cause = harness.ErrContextLimit
				result.window = rejectedSize(combined)
				return result
			}
			if strings.HasPrefix(message, "function tools with reasoning_effort are not supported") && strings.Contains(message, "/v1/chat/completions") && strings.Contains(message, "/v1/responses") {
				return harness.ErrModelToolsRequireResponses
			}
		}
		return result
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.EPIPE):
		return &transientModelError{cause: harness.ErrModelUnavailable, eof: true}
	case isHTTP2Transient(err):
		return &transientModelError{cause: harness.ErrModelUnavailable, eof: true}
	case errors.As(err, &transport):
		return &transientModelError{cause: harness.ErrModelUnavailable, timeout: transport.Timeout()}
	}
	return harness.ErrModelResponseInvalid
}

func isHTTP2Transient(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "rst_stream") || strings.Contains(msg, "goaway") ||
		strings.Contains(msg, "stream error:") || strings.Contains(msg, "http2: server sent goaway") ||
		strings.Contains(msg, "http2: client connection force closed") || strings.Contains(msg, "connection reset by peer")
}

func overflowMessage(message string) bool {
	for _, marker := range []string{"context_length_exceeded", "the input token count exceeds the maximum number of tokens allowed", "prompt is too long", "exceed context limit", "exceeds the context window", "maximum context length"} {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}

// Keep only bounded numeric evidence from an explicit context rejection.
// The provider's message may quote private user input.
var contextSizes = []*regexp.Regexp{
	regexp.MustCompile(`maximum context length (?:is |of )?([0-9][0-9,]*)\s*tokens?\b`),
	regexp.MustCompile(`(?:prompt is too long:\s*|(?:requested|input(?: token count)?|resulted in)[:= ]+)([0-9][0-9,]*)\s*tokens?\b`),
}

func rejectedSize(message string) int64 {
	for _, pattern := range contextSizes {
		if parts := pattern.FindStringSubmatch(message); parts != nil {
			n, err := strconv.ParseInt(strings.ReplaceAll(parts[1], ",", ""), 10, 64)
			if err == nil && n >= 4096 && n <= 16_000_000 {
				return n
			}
		}
	}
	return 0
}
