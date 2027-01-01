// Package provider adds DeerFlow's tool admission checks and stateless
// Responses history to ADK's OpenAI connector. ADK owns the agent loop,
// model client, streaming, tool execution and session persistence.
package provider

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/openai/openai-go/v3/option"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/model/openaimodel"
	"google.golang.org/genai"
)

var (
	ErrMissingTerminal = fmt.Errorf("%w: provider stream has no terminal finish reason", harness.ErrModelResponseInvalid)
	ErrInvalidToolCall = fmt.Errorf("%w: invalid or ambiguous provider tool call", harness.ErrModelResponseInvalid)
	errContext         = errors.New("provider request has no matching ADK model invocation")
)

// Configure binds one OpenAI client configuration to one LLM agent. Call
// once before openaimodel.NewModel and llmagent.New. An agent may serve many
// sessions concurrently. A single session has one writer per agent.
// The caller supplies the resolved API, model, endpoint and credentials.
func Configure(cfg *openaimodel.ClientConfig, modelName string, a *llmagent.Config) error {
	return configure(cfg, modelName, a, false)
}

func configure(cfg *openaimodel.ClientConfig, modelName string, a *llmagent.Config, legacy bool, metrics ...*Metrics) error {
	if cfg == nil || a == nil || modelName == "" || (cfg.API != openaimodel.APIChatCompletions && cfg.API != openaimodel.APIResponses) {
		return errors.New("provider requires an explicit OpenAI API, model and agent")
	}
	base, err := prepareClient(cfg)
	if err != nil {
		return err
	}
	policy, err := streamTimeouts()
	if err != nil {
		return err
	}
	g := &guard{base: base, model: modelName, scope: fmt.Sprintf("%x", sha256.Sum256([]byte(base.String()+"\x00"+cfg.APIKey))), responses: cfg.API == openaimodel.APIResponses, legacy: legacy, policy: policy}
	if len(metrics) > 0 {
		g.metrics = metrics[0]
	}
	cfg.Options = append(cfg.Options, option.WithMiddleware(g.observe))
	if g.responses {
		cfg.Options = append(cfg.Options, option.WithJSONSet("include", []string{"reasoning.encrypted_content"}))
	}
	a.BeforeModelCallbacks = append(slices.Clone(a.BeforeModelCallbacks), g.before)
	a.AfterModelCallbacks = append([]llmagent.AfterModelCallback{g.after}, a.AfterModelCallbacks...)
	a.OnModelErrorCallbacks = append([]llmagent.OnModelErrorCallback{g.failed}, a.OnModelErrorCallbacks...)
	return nil
}

func prepareClient(cfg *openaimodel.ClientConfig) (*url.URL, error) {
	base, err := url.Parse(cfg.BaseURL)
	if err != nil || base.Hostname() == "" || base.User != nil || base.Fragment != "" || (base.Scheme != "http" && base.Scheme != "https") {
		return nil, errors.New("provider requires an explicit HTTP endpoint")
	}
	cfg.Options = append(slices.Clone(cfg.Options), option.WithMaxRetries(0), option.WithJSONSet("store", false))
	// A 307/308 redirect must never forward a private history item to a
	// different endpoint. Keep proxy/TLS settings on the caller's transport.
	client := cfg.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	local := *client
	local.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	cfg.HTTPClient = &local
	return base, nil
}

type guard struct {
	metrics   *Metrics
	base      *url.URL
	model     string
	scope     string
	legacy    bool
	policy    timeouts
	responses bool
	calls     sync.Map // agent.Identity -> *attempt
}

type attempt struct {
	invocation             string
	canceledBeforeResponse func(string)
	stop                   func() bool
	raw                    bytes.Buffer
	stream                 bool
	audio                  bool
	watch                  *watchdog
	history                history
	arguments              []string
	sealed                 func(string, [32]byte, [32]byte) bool
}

// Bound the transient observation, which is never logged or sent to clients.
// This includes the repeated completion snapshot in a Responses stream.
func (a *attempt) Write(p []byte) (int, error) {
	a.watch.traffic()
	if len(p) > 32<<20-a.raw.Len() {
		return 0, errors.New("provider response exceeds capture limit")
	}
	return a.raw.Write(p)
}

func (g *guard) before(ctx agent.Context, req *model.LLMRequest) (*model.LLMResponse, error) {
	id, ok := agent.IdentityFromContext(ctx)
	if !ok {
		return nil, errContext
	}
	// The callback view does not implement RunConfig/Session itself. Read
	// these from a copy of the public invocation context without changing it.
	ic := ctx.WithICDelta(&agent.InvocationContextDelta{})
	if ic == nil || ic.Session() == nil {
		return nil, errContext
	}
	a := &attempt{invocation: ctx.InvocationID(), stream: ic.RunConfig() != nil && ic.RunConfig().StreamingMode == agent.StreamingModeSSE}
	if g.metrics != nil {
		a.canceledBeforeResponse = g.metrics.CanceledBeforeResponse
	}
	for _, c := range req.Contents {
		if c == nil {
			continue
		}
		for _, p := range c.Parts {
			if p != nil && p.InlineData != nil && strings.HasPrefix(p.InlineData.MIMEType, audioPrefix) {
				a.audio = true
			}
		}
	}
	if g.responses {
		if a.audio {
			return nil, harness.ErrModelAudioUnavailable
		}
		if err := a.history.prepare(ic, req, g.scope, g.model); err != nil {
			return nil, err
		}
	}
	if _, busy := g.calls.LoadOrStore(id, a); busy {
		return nil, errors.New("simultaneous provider calls in the same agent session")
	}
	a.stop = context.AfterFunc(ctx, func() { g.calls.CompareAndDelete(id, a) })
	return nil, nil
}

// OpenAI's HTTP middleware receives a derived context, for which ADK exposes
// IdentityFromContext. Tee the actual provider bytes before JSON becomes a map.
func (g *guard) observe(r *http.Request, next option.MiddlewareNext) (*http.Response, error) {
	id, ok := agent.IdentityFromContext(r.Context())
	state, found := g.calls.Load(id)
	if !ok || !found || r.URL.Scheme != g.base.Scheme || !strings.EqualFold(r.URL.Host, g.base.Host) {
		return nil, errContext
	}
	a := state.(*attempt)
	if a.stream {
		r.Header.Set("Accept", "text/event-stream")
	}
	if g.legacy || a.audio {
		if err := chatFields(r, g.legacy, a.audio); err != nil {
			return nil, err
		}
	}
	if err := a.history.restore(r); err != nil {
		return nil, err
	}
	return g.dispatch(a, r, next)
}

func (a *attempt) dispatch(r *http.Request, next option.MiddlewareNext, policy timeouts) (*http.Response, error) {
	a.watch, r = policy.start(r)
	resp, err := next(r)
	if err != nil {
		// Check before watchdog.close cancels its context. Once a response
		// was handed back, even a header-only stream is not resumable.
		if resp == nil && a.stream && a.canceledBeforeResponse != nil && errors.Is(err, context.Canceled) && context.Cause(r.Context()) == context.Canceled {
			a.canceledBeforeResponse(a.invocation)
		}
		return nil, a.watch.close(err)
	}
	resp.Body = &watchedBody{ReadCloser: resp.Body, watch: a.watch}
	if resp.StatusCode/100 == 2 {
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.TeeReader(resp.Body, a), resp.Body}
	}
	return resp, err
}

func (g *guard) take(ctx agent.Context) *attempt {
	id, ok := agent.IdentityFromContext(ctx)
	raw, found := g.calls.Load(id)
	if !ok || !found {
		return nil
	}
	a := raw.(*attempt)
	if a.invocation != ctx.InvocationID() || !g.calls.CompareAndDelete(id, a) {
		return nil
	}
	a.stop()
	return a
}

func (g *guard) failed(ctx agent.Context, _ *model.LLMRequest, err error) (*model.LLMResponse, error) {
	if !g.responses && ctx.Err() == nil && errors.Is(err, openaimodel.ErrNoTextOrToolContent) {
		id, ok := agent.IdentityFromContext(ctx)
		if state, found := g.calls.Load(id); ok && found {
			a := state.(*attempt)
			if a.invocation == ctx.InvocationID() {
				if turn := a.emptyAssistantTurn(); turn != nil {
					// ADK still runs all after-model callbacks for a recovered
					// response. Leave ownership and accounting to those callbacks.
					return turn, nil
				}
			}
		}
	}
	a := g.take(ctx)
	return nil, g.recordFailure(ctx, a.failure(err))
}

func (a *attempt) failure(err error) error {
	cause := modelError(err)
	if a != nil && a.raw.Len() > 0 && (errors.Is(cause, harness.ErrModelUnavailable) || errors.Is(cause, harness.ErrModelRateLimited)) {
		// A partially delivered stream cannot be replayed as a transient
		// rejection, including by the host's bounded approval retry.
		return harness.ErrModelResponseInvalid
	}
	return cause
}

func (g *guard) after(ctx agent.Context, r *model.LLMResponse, err error) (*model.LLMResponse, error) {
	if cause := ctx.Err(); cause != nil {
		g.take(ctx)
		return nil, cause
	}
	if err != nil || r == nil {
		return nil, err
	}
	if r.Partial {
		id, _ := agent.IdentityFromContext(ctx)
		if state, ok := g.calls.Load(id); ok {
			state.(*attempt).watch.progress()
		}
		return nil, nil
	}
	a := g.take(ctx)
	if a == nil {
		if cause := ctx.Err(); cause != nil {
			return nil, cause
		}
		return nil, errContext
	}
	if (a.stream && !r.TurnComplete) || r.FinishReason == "" || r.FinishReason == genai.FinishReasonUnspecified {
		return nil, ErrMissingTerminal
	}
	if a.stream && !g.responses && r.FinishReason == genai.FinishReasonOther {
		r.FinishReason = a.chatFinish()
	}
	calls := slices.Collect(r.FunctionCalls())
	if len(calls) == 0 {
		return nil, nil
	}
	if r.FinishReason != genai.FinishReasonStop || r.Interrupted || r.ErrorCode != "" {
		return nil, ErrInvalidToolCall
	}
	if g.metrics != nil {
		a.sealed = g.metrics.SealedArguments
	}
	if g.responses {
		err = a.checkResponses(calls, r)
	} else {
		err = a.checkChat(calls)
	}
	if err == nil && g.metrics != nil && g.metrics.WireArguments != nil {
		for i, fc := range calls {
			// Secret management arguments must be sealed by the output
			// guard before any other host component receives them.
			if fc.Name != "secret_manage" {
				g.metrics.WireArguments(ctx.InvocationID(), ctx.AgentName(), fc.ID, fc.Name, a.arguments[i])
			}
		}
	}
	return nil, err
}
