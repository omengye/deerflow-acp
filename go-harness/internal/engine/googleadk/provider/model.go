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

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/network"
	openai "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model/openaimodel"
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
	cfg, legacy, err := routeClient(ctx, route)
	if err != nil {
		return err
	}
	if err := tune(cfg, a, route.Provider, sess, thinking, efforts); err != nil {
		return err
	}
	if err := configure(cfg, route.Model, a, legacy, metrics...); err != nil {
		return err
	}
	a.Model, err = openaimodel.NewModel(ctx, route.Model, cfg)
	return err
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

func modelError(err error) error {
	var stop harness.ModelStreamStop
	var api *openai.Error
	var transport net.Error
	switch {
	case errors.As(err, &stop):
		return stop
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	case errors.As(err, &api):
		result := &httpFailure{status: api.StatusCode}
		switch api.StatusCode {
		case http.StatusTooManyRequests:
			result.cause = harness.ErrModelRateLimited
		case 500, 502, 503, 504, 529:
			result.cause = harness.ErrModelUnavailable
		case 400, 413:
			message := strings.ToLower(strings.TrimSpace(api.Message))
			if api.Code == "context_length_exceeded" || overflowMessage(message) {
				result.cause = harness.ErrContextLimit
				result.window = rejectedSize(message)
				return result
			}
			if strings.HasPrefix(message, "function tools with reasoning_effort are not supported") && strings.Contains(message, "/v1/chat/completions") && strings.Contains(message, "/v1/responses") {
				return harness.ErrModelToolsRequireResponses
			}
		}
		return result
	case errors.As(err, &transport), errors.Is(err, io.ErrUnexpectedEOF):
		return harness.ErrModelUnavailable
	}
	return harness.ErrModelResponseInvalid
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
