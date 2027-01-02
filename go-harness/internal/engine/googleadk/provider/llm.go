package provider

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	openai "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/tidwall/sjson"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

type llmAttemptKey struct{}

const ChatReasoningKey = "deerflow_chat_reasoning_v1"

type llmAttempt struct {
	invocation             string
	author                 string
	stream                 bool
	agentBound             bool
	deferredErr            error
	cacheMarked            bool
	bypassCache            bool
	canceledBeforeResponse func(string)
	stop                   func() bool
	watch                  *watchdog
	body                   *sseWatchBody
	errBody                []byte
	rejectedStatus         int
	history                history
	chatReasoning          map[string]string
}

func (a *llmAttempt) progress() {
	if a != nil && a.watch != nil {
		a.watch.progress()
	}
}

func (a *llmAttempt) hasData() bool {
	return a != nil && a.body != nil && a.body.HasData()
}

func (a *llmAttempt) classifyError(err error) error {
	var raw []byte
	if a != nil {
		raw = a.errBody
	}
	// The SDK can return only a decoding error for an HTML/plain text
	// rejection. Keep the actual last HTTP status even in that case.
	var api *openai.Error
	var stop harness.ModelStreamStop
	if a != nil && a.rejectedStatus != 0 && !errors.As(err, &api) &&
		!errors.As(err, &stop) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		err = &openai.Error{StatusCode: a.rejectedStatus}
	}
	cause := modelError(err, raw)
	if a != nil && a.hasData() && (errors.Is(cause, harness.ErrModelUnavailable) || errors.Is(cause, harness.ErrModelRateLimited)) {
		// A partially delivered stream cannot be replayed as a transient
		// rejection, including by the host's bounded approval retry.
		return harness.ErrModelResponseInvalid
	}
	return cause
}

type rawToolCall struct {
	index int
	id    string
	name  string
	raw   string
	part  *genai.Part
}

type llmSpec struct {
	modelName      string
	apiKey         string
	baseURL        string
	httpClient     *http.Client
	responses      bool
	legacy         bool
	extraJSON      map[string]any
	thinkingActive bool
	metrics        *Metrics
}

// thinLLM implements Google ADK's model.LLM directly on top of openai-go/v3
// without ADK's experimental openaimodel or full-body TeeReader workarounds.
type thinLLM struct {
	client          openai.Client
	base            *url.URL
	scope           string
	modelName       string
	apiKey          string
	responses       bool
	legacy          bool
	policy          timeouts
	extraJSON       map[string]any
	thinkingActive  bool
	cacheRoute      cacheRoute
	imageGeneration bool
	metrics         *Metrics
	calls           sync.Map // agent.Identity -> *llmAttempt
	afterCalls      sync.Map // agent.Identity -> *llmAttempt
}

func newThinLLM(spec llmSpec) (*thinLLM, error) {
	if strings.TrimSpace(spec.modelName) == "" {
		return nil, invalid("missing model")
	}
	base, err := url.Parse(spec.baseURL)
	if err != nil || base.Hostname() == "" || base.User != nil || base.Fragment != "" || (base.Scheme != "http" && base.Scheme != "https") {
		return nil, errors.New("provider requires an explicit HTTP endpoint")
	}
	policy, err := streamTimeouts()
	if err != nil {
		return nil, err
	}
	client := spec.httpClient
	if client == nil {
		client = http.DefaultClient
	}
	local := *client
	local.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	apiLabel := harness.ModelAPIChatCompletions
	if spec.responses {
		apiLabel = harness.ModelAPIResponses
	}
	l := &thinLLM{
		base:            base,
		scope:           fmt.Sprintf("%x", sha256.Sum256([]byte(base.String()+"\x00"+spec.apiKey))),
		modelName:       spec.modelName,
		apiKey:          spec.apiKey,
		responses:       spec.responses,
		legacy:          spec.legacy,
		policy:          policy,
		extraJSON:       spec.extraJSON,
		thinkingActive:  spec.thinkingActive,
		cacheRoute:      enabledCacheRoute(spec.baseURL, spec.modelName, string(apiLabel)),
		imageGeneration: spec.responses && spec.metrics != nil && spec.metrics.ImageGeneration,
		metrics:         spec.metrics,
	}
	opts := []option.RequestOption{
		option.WithBaseURL(spec.baseURL),
		option.WithAPIKey(spec.apiKey),
		option.WithAdminAPIKey(""),
		option.WithHTTPClient(&local),
		option.WithMaxRetries(0),
		option.WithMiddleware(l.middleware),
	}
	l.client = openai.NewClient(opts...)
	return l, nil
}

func (l *thinLLM) bindAgent(a *llmagent.Config) {
	a.BeforeModelCallbacks = append(slices.Clone(a.BeforeModelCallbacks), l.beforeModel)
	a.AfterModelCallbacks = append(slices.Clone(a.AfterModelCallbacks), l.afterModel)
	a.OnModelErrorCallbacks = append([]llmagent.OnModelErrorCallback{l.onModelError}, a.OnModelErrorCallbacks...)
}

func (l *thinLLM) beforeModel(ctx agent.Context, req *model.LLMRequest) (*model.LLMResponse, error) {
	id, ok := agent.IdentityFromContext(ctx)
	if !ok {
		return nil, errContext
	}
	ic := ctx.WithICDelta(&agent.InvocationContextDelta{})
	if ic == nil || ic.Session() == nil {
		return nil, errContext
	}
	att := &llmAttempt{
		invocation: ctx.InvocationID(),
		author:     ctx.AgentName(),
		stream:     ic.RunConfig() != nil && ic.RunConfig().StreamingMode == agent.StreamingModeSSE,
		agentBound: true,
	}
	if l.metrics != nil {
		att.canceledBeforeResponse = l.metrics.CanceledBeforeResponse
	}
	if l.responses {
		for _, c := range req.Contents {
			if c == nil {
				continue
			}
			for _, p := range c.Parts {
				if p != nil && p.InlineData != nil && isAudioMIME(p.InlineData.MIMEType) {
					return nil, harness.ErrModelAudioUnavailable
				}
			}
		}
		if err := att.history.prepare(ic, req, l.scope, l.modelName); err != nil {
			return nil, err
		}
	} else {
		// ADK may strip Thought parts from req.Contents when replaying history.
		// Recover this agent's reasoning_content for assistant tool_calls turns
		// from the session's durable events / CustomMetadata so DeepSeek/Qwen/
		// Kimi thinking models receive valid tool_calls replay.
		for ev := range ic.Session().Events().All() {
			if ev == nil || ev.Author != att.author || ev.Content == nil {
				continue
			}
			reasoning, _ := ev.CustomMetadata[ChatReasoningKey].(string)
			if reasoning == "" {
				var tb strings.Builder
				for _, p := range ev.Content.Parts {
					if p != nil && p.Thought && p.Text != "" {
						tb.WriteString(p.Text)
					}
				}
				reasoning = tb.String()
			}
			if reasoning == "" {
				continue
			}
			for _, p := range ev.Content.Parts {
				if p != nil && p.FunctionCall != nil && p.FunctionCall.ID != "" {
					if att.chatReasoning == nil {
						att.chatReasoning = make(map[string]string)
					}
					att.chatReasoning[p.FunctionCall.ID] = reasoning
				}
			}
		}
	}
	if _, busy := l.calls.LoadOrStore(id, att); busy {
		return nil, errors.New("simultaneous provider calls in the same agent session")
	}
	att.stop = context.AfterFunc(ctx, func() {
		l.calls.CompareAndDelete(id, att)
		l.afterCalls.CompareAndDelete(id, att)
	})
	return nil, nil
}

func (l *thinLLM) takeAttempt(ctx context.Context) (agent.Identity, *llmAttempt, bool) {
	if id, ok := agent.IdentityFromContext(ctx); ok {
		if raw, found := l.calls.Load(id); found {
			att := raw.(*llmAttempt)
			if l.calls.CompareAndDelete(id, att) {
				if att.agentBound {
					l.afterCalls.Store(id, att)
				} else if att.stop != nil {
					att.stop()
				}
				return id, att, true
			}
		}
	}
	return agent.Identity{}, nil, false
}

func (l *thinLLM) takeAfterAttempt(ctx context.Context) *llmAttempt {
	if id, ok := agent.IdentityFromContext(ctx); ok {
		if raw, found := l.afterCalls.LoadAndDelete(id); found {
			att := raw.(*llmAttempt)
			if att.stop != nil {
				att.stop()
			}
			return att
		}
	}
	return nil
}

func (l *thinLLM) afterModel(ctx agent.Context, r *model.LLMResponse, err error) (*model.LLMResponse, error) {
	if err != nil {
		l.takeAfterAttempt(ctx)
		return nil, err
	}
	if r == nil || r.Partial {
		return nil, nil
	}
	att := l.takeAfterAttempt(ctx)
	if att != nil && att.deferredErr != nil {
		return nil, l.recordFailure(ctx, att.deferredErr)
	}
	return nil, nil
}

func (l *thinLLM) onModelError(ctx agent.Context, _ *model.LLMRequest, err error) (*model.LLMResponse, error) {
	// Clean up any attempt left behind if a callback or wrapper failed before
	// GenerateContent or AfterModel ran.
	if _, att, ok := l.takeAttempt(ctx); ok && att != nil {
		l.takeAfterAttempt(ctx)
		return nil, l.recordFailure(ctx, att.classifyError(err))
	}
	l.takeAfterAttempt(ctx)
	return nil, err
}

func (l *thinLLM) recordFailure(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if l.metrics != nil && l.metrics.Failure != nil {
		l.metrics.Failure(err)
	}
	return err
}

func (l *thinLLM) Name() string                     { return l.modelName }
func (l *thinLLM) Capabilities() model.Capabilities { return model.Capabilities{} }

func (l *thinLLM) GenerateContent(ctx context.Context, req *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		id, att, hasID := l.takeAttempt(ctx)
		if att == nil {
			att = &llmAttempt{stream: stream}
			if l.metrics != nil {
				att.canceledBeforeResponse = l.metrics.CanceledBeforeResponse
			}
		} else {
			att.stream = stream
		}
		clearAfter := func() {
			if hasID && att.agentBound {
				l.afterCalls.CompareAndDelete(id, att)
				if att.stop != nil {
					att.stop()
				}
			}
		}
		reqCtx := context.WithValue(ctx, llmAttemptKey{}, att)
		for priming := 0; ; priming++ {
			var seq iter.Seq2[*model.LLMResponse, error]
			if l.responses {
				seq = l.generateResponses(reqCtx, att, req, stream)
			} else {
				seq = l.generateChat(reqCtx, att, req, stream)
			}
			retryEmptyStream := false
			for resp, err := range seq {
				if err != nil {
					// Empty 200 SSE stream (0 payload frames before EOF): retry once
					// before any data has been yielded to the caller.
					if stream && priming == 0 && !att.hasData() && ctx.Err() == nil &&
						(errors.Is(err, ErrMissingTerminal) || errors.Is(err, io.EOF)) {
						if l.metrics != nil && l.metrics.Retry != nil {
							cap, retryErr := l.metrics.Retry(ctx, http.StatusBadGateway, 1, 1, 0)
							if retryErr == nil {
								if cap > 0 && req != nil {
									if req.Config == nil {
										req.Config = &genai.GenerateContentConfig{}
									}
									req.Config.MaxOutputTokens = int32(cap)
								}
								att.body = nil
								att.errBody = nil
								retryEmptyStream = true
								break
							}
							err = retryErr
						} else {
							att.body = nil
							att.errBody = nil
							retryEmptyStream = true
							break
						}
					}
					clearAfter()
					classified := err
					var stop harness.ModelStreamStop
					var imgErr *harness.ImageGenerationError
					if l.imageGeneration {
						classified = classifyResponsesImageError(classified)
					}
					if !errors.As(classified, &stop) && !errors.As(classified, &imgErr) &&
						!errors.Is(classified, ErrMissingTerminal) && !errors.Is(classified, ErrInvalidToolCall) &&
						!errors.Is(classified, harness.ErrModelAudioUnavailable) && !errors.Is(classified, harness.ErrModelVisionUnavailable) &&
						!errors.Is(classified, harness.ErrInvalidInput) && !errors.Is(classified, harness.ErrPermissionDenied) {
						classified = att.classifyError(classified)
					}
					classified = l.recordFailure(ctx, classified)
					yield(nil, classified)
					return
				}
				if !yield(resp, nil) {
					clearAfter()
					return
				}
			}
			if !retryEmptyStream {
				return
			}
		}
	}
}

func (l *thinLLM) middleware(r *http.Request, next option.MiddlewareNext) (response *http.Response, failure error) {
	if r.URL.Scheme != l.base.Scheme || !strings.EqualFold(r.URL.Host, l.base.Host) {
		return nil, errContext
	}
	att, _ := r.Context().Value(llmAttemptKey{}).(*llmAttempt)
	if att == nil {
		return nil, errContext
	}
	// Remember only a rejection actually handed back to the SDK. A discarded
	// response must not mask a later retry/ledger failure or cancellation.
	defer func() {
		att.rejectedStatus = 0
		if failure == nil && response != nil && response.StatusCode >= 400 && response.StatusCode <= 599 {
			att.rejectedStatus = response.StatusCode
		}
	}()
	cleanHeaders := func(req *http.Request) {
		req.Header = make(http.Header)
		req.Header.Set("Content-Type", "application/json")
		if att.stream {
			req.Header.Set("Accept", "text/event-stream")
		} else {
			req.Header.Set("Accept", "application/json")
		}
		if l.apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+l.apiKey)
		}
	}
	cleanHeaders(r)

	doOnce := func(req *http.Request) (*http.Response, error) {
		att.errBody = nil
		watch, watchedReq := l.policy.start(req)
		att.watch = watch
		resp, err := next(watchedReq)
		if err != nil {
			if resp == nil && att.stream && att.canceledBeforeResponse != nil &&
				errors.Is(err, context.Canceled) && context.Cause(watchedReq.Context()) == context.Canceled {
				att.canceledBeforeResponse(att.invocation)
			}
			return nil, watch.close(err)
		}
		if resp.StatusCode/100 == 2 {
			body := &sseWatchBody{ReadCloser: resp.Body, watch: watch, sse: att.stream}
			att.body = body
			resp.Body = body
			return resp, nil
		}
		// Closing the watchdog cancels the HTTP body. The SDK still needs
		// that body to construct the error, even after headers were flushed.
		if resp.Body == nil {
			watch.close(nil)
			return resp, nil
		}
		resp.Body = &watchedBody{ReadCloser: resp.Body, watch: watch}
		if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusRequestEntityTooLarge {
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
			att.errBody = raw
			resp.Body = struct {
				io.Reader
				io.Closer
			}{io.MultiReader(bytes.NewReader(raw), resp.Body), resp.Body}
		}
		return resp, nil
	}

	// Canonicalize tools (both APIs) and optionally inject prompt cache_control
	// on Chat Completions while retaining the clean canonical body for 400 fallback.
	var baseBody []byte
	if r.Body != nil {
		raw, err := io.ReadAll(r.Body)
		r.Body.Close()
		if err != nil {
			return nil, err
		}
		canonical, _, err := applyPromptCache(raw, cacheRoute{}, !l.responses, true)
		if err != nil {
			return nil, err
		}
		baseBody = canonical
		wired, marked, err := applyPromptCache(baseBody, l.cacheRoute, !l.responses, att.bypassCache)
		if err != nil {
			return nil, err
		}
		att.cacheMarked = marked
		setBody(r, wired)
	}

	m := l.metrics
	if m == nil || m.Retry == nil {
		resp, err := doOnce(r)
		if err == nil && resp != nil && resp.StatusCode == http.StatusBadRequest && att.cacheMarked && !att.bypassCache && rejectsCacheControl(att.errBody) {
			if resp.Body != nil {
				resp.Body.Close()
			}
			l.cacheRoute.reject()
			att.bypassCache = true
			att.cacheMarked = false
			att.errBody = nil
			r = r.Clone(r.Context())
			cleanHeaders(r)
			setBody(r, baseBody)
			return doOnce(r)
		}
		return resp, err
	}
	for retry := 0; ; retry++ {
		if err := r.Context().Err(); err != nil {
			return nil, err
		}
		resp, err := doOnce(r)
		var status int
		if resp != nil {
			status = resp.StatusCode
		}
		if err == nil && status == http.StatusBadRequest && att.cacheMarked && !att.bypassCache && rejectsCacheControl(att.errBody) {
			if resp.Body != nil {
				resp.Body.Close()
			}
			l.cacheRoute.reject()
			att.bypassCache = true
			att.cacheMarked = false
			att.errBody = nil
			cap, retryErr := m.Retry(r.Context(), status, 1, 1, 0)
			if retryErr != nil {
				return nil, retryErr
			}
			if err := r.Context().Err(); err != nil {
				return nil, err
			}
			r = r.Clone(r.Context())
			cleanHeaders(r)
			raw := baseBody
			if cap > 0 {
				field := "max_completion_tokens"
				if l.responses {
					field = "max_output_tokens"
				} else if l.legacy {
					field = "max_tokens"
				}
				if updated, setErr := sjson.SetBytes(raw, field, cap); setErr == nil {
					raw = updated
				}
			}
			setBody(r, raw)
			retry--
			continue
		}
		limit := 6
		delay := min(2*time.Second<<retry, time.Minute)
		switch {
		case err != nil:
			if resp != nil || !errors.Is(modelError(err), harness.ErrModelUnavailable) {
				return resp, err
			}
		case status == http.StatusTooManyRequests:
			limit = 3
			delay = time.Second << retry
		case status == 500 || status == 502 || status == 503 || status == 504 || status == 529:
		default:
			return resp, err
		}
		if resp != nil {
			if ra := parseRetryAfter(resp.Header); ra > delay {
				delay = ra
			}
		}
		if retry >= limit || r.Context().Err() != nil || att.hasData() {
			return resp, err
		}
		if resp != nil && resp.Body != nil {
			resp.Body.Close()
		}
		cap, err := m.Retry(r.Context(), status, retry+1, limit, delay)
		if err != nil {
			return nil, err
		}
		if err := r.Context().Err(); err != nil {
			return nil, err
		}
		r = r.Clone(r.Context())
		cleanHeaders(r)
		body, err := r.GetBody()
		if err != nil {
			return nil, err
		}
		if cap <= 0 {
			r.Body = body
			continue
		}
		raw, err := io.ReadAll(body)
		body.Close()
		if err != nil {
			return nil, err
		}
		field := "max_completion_tokens"
		if l.responses {
			field = "max_output_tokens"
		} else if l.legacy {
			field = "max_tokens"
		}
		raw, err = sjson.SetBytes(raw, field, cap)
		if err != nil {
			return nil, err
		}
		setBody(r, raw)
	}
}

func (l *thinLLM) extraOptions() []option.RequestOption {
	if len(l.extraJSON) == 0 {
		return nil
	}
	keys := make([]string, 0, len(l.extraJSON))
	for k := range l.extraJSON {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	opts := make([]option.RequestOption, 0, len(keys))
	for _, k := range keys {
		opts = append(opts, option.WithJSONSet(k, l.extraJSON[k]))
	}
	return opts
}

// normalizeToolArgs strips optional outer markdown ```json fences and normalizes
// empty or "null" 0-arg tool payloads to "{}" before strict ADKObject validation.
func normalizeToolArgs(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "```") {
		if nl := strings.IndexByte(s, '\n'); nl >= 0 {
			body := s[nl+1:]
			if end := strings.LastIndex(body, "```"); end >= 0 {
				if strings.TrimSpace(body[end+3:]) == "" {
					s = strings.TrimSpace(body[:end])
				}
			}
		}
	}
	if s == "" || s == "null" {
		return "{}"
	}
	return s
}

func normalizeFinishReason(raw string) genai.FinishReason {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return genai.FinishReasonUnspecified
	case "stop", "end_turn", "tool_calls", "function_call":
		return genai.FinishReasonStop
	case "length", "max_tokens", "max_output_tokens":
		return genai.FinishReasonMaxTokens
	case "content_filter", "refusal":
		return genai.FinishReasonSafety
	default:
		return genai.FinishReasonOther
	}
}

// finalizeAndSeal validates every tool call strictly via toolargs.ADKObject,
// parses arguments, notifies Metrics.WireArguments for non-secret tools, and
// seals secret_manage values BEFORE the LLMResponse is yielded to ADK.
func (l *thinLLM) finalizeAndSeal(att *llmAttempt, resp *model.LLMResponse, calls []rawToolCall) error {
	if len(calls) > 0 {
		var invalidErr error
		if resp.FinishReason != genai.FinishReasonStop || resp.Interrupted || resp.ErrorCode != "" {
			if att == nil || !att.agentBound {
				return ErrInvalidToolCall
			}
			invalidErr = ErrInvalidToolCall
		}
		seen := make(map[string]bool, len(calls))
		normalized := make([]string, len(calls))
		for i, c := range calls {
			if c.id == "" || c.name == "" || seen[c.id] {
				if att == nil || !att.agentBound {
					return ErrInvalidToolCall
				}
				invalidErr = ErrInvalidToolCall
			}
			seen[c.id] = true
			wire := normalizeToolArgs(c.raw)
			if !validObject(wire, strings.HasPrefix(c.name, "mcp_")) {
				if att == nil || !att.agentBound {
					return ErrInvalidToolCall
				}
				invalidErr = ErrInvalidToolCall
			}
			var args map[string]any
			if err := json.Unmarshal([]byte(wire), &args); err != nil || args == nil {
				return ErrInvalidToolCall
			}
			c.part.FunctionCall.Args = args
			normalized[i] = wire
		}
		if l.metrics != nil && l.metrics.SealSecrets != nil {
			if err := l.metrics.SealSecrets(resp); err != nil {
				return err
			}
		}
		if invalidErr != nil {
			att.deferredErr = invalidErr
			return nil
		}
		if l.metrics != nil && l.metrics.WireArguments != nil {
			for i, c := range calls {
				if c.name != "secret_manage" {
					l.metrics.WireArguments(att.invocation, att.author, c.id, c.name, normalized[i])
				}
			}
		}
	}
	preventThoughtOnlyLoop(resp)
	return nil
}

// preventThoughtOnlyLoop avoids ADK's isThoughtOnlyTurn 10-call loop when a
// reasoning model hits FinishReasonMaxTokens or FinishReasonSafety with only
// Thought parts and no surfaced answer.
func preventThoughtOnlyLoop(resp *model.LLMResponse) {
	if resp == nil || resp.Content == nil || len(resp.Content.Parts) == 0 {
		return
	}
	if resp.FinishReason != genai.FinishReasonMaxTokens && resp.FinishReason != genai.FinishReasonSafety {
		return
	}
	for _, p := range resp.Content.Parts {
		if p != nil && !p.Thought {
			return
		}
	}
	resp.Content.Parts = append(resp.Content.Parts, &genai.Part{Text: ""})
}

func isAudioMIME(mime string) bool {
	return strings.HasPrefix(mime, "audio/") || strings.HasPrefix(mime, audioPrefix)
}

func audioFormatFromMIME(mime string) (string, bool) {
	if rest, ok := strings.CutPrefix(mime, audioPrefix); ok {
		mime = "audio/" + rest
	}
	switch strings.ToLower(strings.TrimSpace(mime)) {
	case "audio/wav", "audio/x-wav":
		return "wav", true
	case "audio/mpeg", "audio/mp3":
		return "mp3", true
	default:
		return "", false
	}
}

func extractJSONSchema(decl *genai.FunctionDeclaration) map[string]any {
	if decl == nil {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	if decl.ParametersJsonSchema != nil {
		if m, ok := toSchemaMap(decl.ParametersJsonSchema); ok {
			return m
		}
	}
	if decl.Parameters != nil {
		if m, ok := toSchemaMap(decl.Parameters); ok {
			return m
		}
	}
	return map[string]any{"type": "object", "properties": map[string]any{}}
}

func toSchemaMap(v any) (map[string]any, bool) {
	if v == nil {
		return nil, false
	}
	if m, ok := v.(map[string]any); ok {
		return m, true
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, false
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return nil, false
	}
	return m, true
}

func thinkingEffortFromConfig(cfg *genai.GenerateContentConfig) string {
	if cfg == nil || cfg.ThinkingConfig == nil {
		return ""
	}
	tc := cfg.ThinkingConfig
	if tc.ThinkingBudget != nil && *tc.ThinkingBudget == 0 {
		return "none"
	}
	if tc.ThinkingLevel != "" {
		return strings.ToLower(string(tc.ThinkingLevel))
	}
	return ""
}
