package eino

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	durablebudget "github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/circuitbreaker"
	"github.com/omengye/deerflow-acp/go-harness/internal/modelstream"
	"github.com/omengye/deerflow-acp/go-harness/internal/telemetry"
)

// runIO separates checkpoint persistence from cancellable external work. Native
// immediate cancellation can finish its graph before a provider stream exits;
// this tracker joins cooperative model/tool calls before releasing the run.
type runIO struct {
	mu        sync.Mutex
	closed    bool
	parent    context.Context
	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	err       error
	effectErr error
	role      bool
}

func newRunIO(ctx context.Context) *runIO {
	ioCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	return &runIO{ctx: ioCtx, parent: ctx, cancel: cancel}
}

func (r *runIO) begin(ctx context.Context) (context.Context, func(), error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, nil, context.Canceled
	}
	// The native cancel monitor may not have run yet. Do not admit a fresh
	// continuation (or tool) after the owning caller has already cancelled.
	if r.parent != nil && r.parent.Err() != nil {
		return nil, nil, r.parent.Err()
	}
	r.wg.Add(1)
	workCtx, cancel := context.WithCancel(ctx)
	stopHook := context.AfterFunc(r.ctx, cancel)
	var once sync.Once
	return workCtx, func() { once.Do(func() { stopHook(); cancel(); r.wg.Done() }) }, nil
}

func (r *runIO) beginEffect(ctx context.Context) (context.Context, func(), error) {
	tracked, finish, err := r.begin(ctx)
	if err != nil {
		return nil, nil, err
	}
	release, err := beginRoleWork(tracked)
	if err != nil {
		finish()
		return nil, nil, err
	}
	return tracked, func() { release(); finish() }, nil
}

func (r *runIO) stop()         { r.mu.Lock(); r.closed = true; r.cancel(); r.mu.Unlock() }
func (r *runIO) closeAndWait() { r.stop(); r.wg.Wait() }
func (r *runIO) recordError(err error) {
	err = withoutNativeTermination(err)
	if err == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.err = errors.Join(r.err, err)
}
func (r *runIO) failure() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return errors.Join(r.err, r.effectErr)
}

// Cancellation of a started tool is not evidence that the tool had no effect.
// Keep this separately from native cancellation filtering, including late
// results observed while joining the role after its iterator has ended.
func (r *runIO) recordUnconfirmedEffect(err error) {
	if !r.role || err == nil || certifiedToolOutcome(err) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.effectErr = errors.Join(r.effectErr, &roleEffectFailure{cause: err})
}

// relayStream owns upstream reads through terminal EOF. A provider may send its
// error before deferred HTTP/process cleanup runs, so merely reading one error
// does not establish teardown. Providers must honor their cancelled context.
func relayStream[T any](source *schema.StreamReader[T], finish func(), onChunk func(T) (T, error), onError func(error), observers ...func(T) error) *schema.StreamReader[T] {
	return relayMappedStream(source, finish, onChunk, onError, nil, nil, observers...)
}

func relayMappedStream[T any](source *schema.StreamReader[T], finish func(), onChunk func(T) (T, error), onError func(error), sourceError func(error) error, cancelRead func(), observers ...func(T) error) *schema.StreamReader[T] {
	reader, writer := schema.Pipe[T](1)
	go func() {
		defer finish()
		defer source.Close()
		defer writer.Close()
		if cancelRead != nil {
			defer modelClosePulse(writer, cancelRead)()
		}
		draining := false
		for {
			chunk, err := source.Recv()
			if errors.Is(err, io.EOF) {
				return
			}
			if err != nil && sourceError != nil {
				err = sourceError(err)
			}
			if err != nil && onError != nil {
				onError(err)
			}
			if err == nil {
				for _, observe := range observers {
					if observeErr := observe(chunk); observeErr != nil {
						if onError != nil {
							onError(observeErr)
						}
						if !draining {
							var zero T
							writer.Send(zero, observeErr)
							draining = true
						}
					}
				}
			}
			if draining {
				continue
			}
			if err != nil {
				var zero T
				writer.Send(zero, err)
				draining = true
				continue
			}
			if onChunk != nil {
				mapped, callbackErr := onChunk(chunk)
				if callbackErr != nil {
					if onError != nil {
						onError(callbackErr)
					}
					var zero T
					writer.Send(zero, callbackErr)
					draining = true
					continue
				}
				chunk = mapped
			}
			if closed := writer.Send(chunk, nil); closed {
				if cancelRead != nil {
					cancelRead()
				}
				draining = true
			}
		}
	}()
	return reader
}

type modelLifecycle struct {
	window       *windowObservation
	stablePrefix string
	adk.BaseChatModelAgentMiddleware
	outputLimits        harness.ModelOutputLimits
	contextWindow       int
	compactionThreshold int64
	isMCPTool           func(string) bool
	contextCapture      *contextUsageCapture
	breaker             *circuitbreaker.Registry
	circuitKey          string
	modelName           string
	io                  *runIO
	budget              *runBudget
	sink                *eventSink
	media               *mediaProjection
	settings            harness.AgentModelSettings
	tuning              *roleModelTuning
	role                bool
}

func (m *modelLifecycle) WrapModel(_ context.Context, inner model.BaseModel[*schema.Message], _ *adk.ModelContext) (model.BaseModel[*schema.Message], error) {
	return &trackedModel{window: m.window, stablePrefix: m.stablePrefix, inner: inner, nativeEndpoint: true, io: m.io, budget: m.budget, sink: m.sink, media: m.media, settings: m.settings, tuning: m.tuning, role: m.role, contextWindow: m.contextWindow, compactionThreshold: m.compactionThreshold, isMCPTool: m.isMCPTool, contextCapture: m.contextCapture, breaker: m.breaker, circuitKey: m.circuitKey, modelName: m.modelName, outputLimits: m.outputLimits}, nil
}

type trackedModel struct {
	window              *windowObservation
	purpose             string
	stablePrefix        string
	permissionReview    bool
	outputLimits        harness.ModelOutputLimits
	contextWindow       int
	compactionThreshold int64
	isMCPTool           func(string) bool
	contextCapture      *contextUsageCapture
	breaker             *circuitbreaker.Registry
	circuitKey          string
	modelName           string
	inner               model.BaseModel[*schema.Message]
	nativeEndpoint      bool
	io                  *runIO
	budget              *runBudget
	sink                *eventSink
	media               *mediaProjection
	settings            harness.AgentModelSettings
	tuning              *roleModelTuning
	role                bool
}

func (m *trackedModel) captureContextBreakdown(ctx context.Context, input []*schema.Message, opts []model.Option) {
	if m.contextCapture == nil || !m.nativeEndpoint || m.role || IsDelegatedToolContext(ctx) {
		return
	}
	common := model.GetCommonOptions(&model.Options{}, opts...)
	breakdown, err := estimateContextBreakdown(input, common.Tools, m.isMCPTool)
	if err != nil {
		return
	}
	limit := m.outputLimits.Effective()
	if common.MaxTokens != nil && *common.MaxTokens > 0 && (limit == 0 || *common.MaxTokens < limit) {
		limit = *common.MaxTokens
	}
	scale := contextEstimateScale(ctx)
	if scale <= 1 {
		scale = 0
	}
	m.contextCapture.record(contextSnapshot{
		effectiveWindow:     m.contextWindow,
		breakdown:           breakdown,
		compactionThreshold: m.compactionThreshold,
		outputReserve:       contextOutputReserve(m.contextWindow, limit),
		estimateScale:       scale,
		valid:               true,
	})
}

func (m *trackedModel) Generate(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	return m.boundedGenerate(ctx, input, opts...)
}

func (m *trackedModel) generateAttempt(ctx context.Context, input []*schema.Message, opts ...model.Option) (result *schema.Message, resultErr error) {
	ctx, span := telemetry.StartSpan(ctx, "gen_ai.chat", telemetry.SpanKindClient,
		telemetry.String("gen_ai.system", "openai"),
		telemetry.String("gen_ai.operation.name", "chat"),
		telemetry.String("gen_ai.request.model", m.modelName),
		telemetry.String("langfuse.observation.type", "generation"),
		telemetry.Bool("deerflow.permission_review", m.permissionReview),
	)
	if !m.permissionReview {
		if !m.nativeEndpoint {
			input = auxiliaryInput(input)
		}
		input = m.budget.inputWithBudgetAdvice(ctx, argumentRetryInput(input, opts))
	}
	opts = roleModelOptions(m.settings, opts)
	ctx, finish, err := m.io.beginEffect(ctx)
	if err != nil {
		m.recordAdmissionFailure(err)
		span.SetError(err)
		span.End()
		return nil, err
	}
	defer finish()
	if m.media != nil {
		input, err = m.media.hydrate(ctx, input, opts)
		if err != nil {
			span.SetError(err)
			span.End()
			return nil, err
		}
	}
	opts, err = m.windowOptions(input, opts)
	if err != nil {
		span.SetError(err)
		span.End()
		return nil, err
	}
	reservation, opts, err := m.budget.reserveContext(ctx, input, opts)
	if err != nil {
		m.recordAdmissionFailure(err)
		span.SetError(err)
		span.End()
		return nil, err
	}
	complete := false
	defer func() {
		resultErr = errors.Join(resultErr, m.settle(ctx, reservation, complete && ctx.Err() == nil, resultErr, span))
		if span != nil {
			if result != nil {
				span.SetContent("gen_ai.completion", result.Content)
			}
			if resultErr != nil {
				span.SetError(resultErr)
			}
			span.End()
		}
	}()
	opts = m.providerOptions(opts)
	endModel := beginRoleActivity(ctx, "model")
	if err = m.applySteering(ctx, input); err != nil {
		endModel()
		complete = true
		return nil, err
	}
	m.captureContextBreakdown(ctx, input, opts)
	reservation.startedAt = time.Now()
	observe := func(chunk *schema.Message) error {
		if reservation.firstTokenAt.IsZero() && effectiveMessage(chunk) {
			reservation.firstTokenAt = time.Now()
		}
		return reservation.observe(chunk)
	}
	var msg *schema.Message
	if m.nativeEndpoint {
		// Eino supplies a Generate-only middleware endpoint for synchronous
		// runners. Preserve that chain; its terminal model still streams HTTP.
		msg, err = m.inner.Generate(ctx, input, opts...)
		err = errors.Join(err, observe(msg))
	} else {
		// Optional calls retain their own failure policy and shared budget.
		msg, err = modelstream.GenerateObserved(ctx, m.inner, input, observe, opts...)
	}
	endModel()
	providerErr := m.modelError(err)
	err = nil
	if m.media != nil {
		msg, err = m.media.normalizeProviderOutput(ctx, msg, &modelImageLimit{})
	} else if msg != nil {
		err = validateProviderOutput(msg, "")
	}
	complete = err == nil && providerErr == nil
	if err != nil || providerErr != nil {
		return nil, errors.Join(providerErr, err)
	}
	return msg, nil
}
func (m *trackedModel) Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	return retryRejectedModel(ctx, m, func(work context.Context) (*schema.StreamReader[*schema.Message], error) {
		return m.streamAttempt(work, input, opts...)
	})
}

func (m *trackedModel) streamAttempt(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	ctx, span := telemetry.StartSpan(ctx, "gen_ai.chat", telemetry.SpanKindClient,
		telemetry.String("gen_ai.system", "openai"),
		telemetry.String("gen_ai.operation.name", "chat"),
		telemetry.String("gen_ai.request.model", m.modelName),
		telemetry.String("langfuse.observation.type", "generation"),
		telemetry.Bool("deerflow.streaming", true),
	)
	if !m.nativeEndpoint {
		input = auxiliaryInput(input)
	}
	input = m.budget.inputWithBudgetAdvice(ctx, argumentRetryInput(input, opts))
	opts = roleModelOptions(m.settings, opts)
	ctx, finish, err := m.io.beginEffect(ctx)
	if err != nil {
		m.recordAdmissionFailure(err)
		span.SetError(err)
		span.End()
		return nil, err
	}
	if m.media != nil {
		input, err = m.media.hydrate(ctx, input, opts)
		if err != nil {
			finish()
			span.SetError(err)
			span.End()
			return nil, err
		}
	}
	opts, err = m.windowOptions(input, opts)
	if err != nil {
		finish()
		span.SetError(err)
		span.End()
		return nil, err
	}
	reservation, opts, err := m.budget.reserveContext(ctx, input, opts)
	if err != nil {
		m.recordAdmissionFailure(err)
		finish()
		span.SetError(err)
		span.End()
		return nil, err
	}
	opts = m.providerOptions(opts)
	endModel := beginRoleActivity(ctx, "model")
	if err = m.applySteering(ctx, input); err != nil {
		endModel()
		err = errors.Join(err, m.settle(ctx, reservation, true, err, span))
		finish()
		span.SetError(err)
		span.End()
		return nil, err
	}
	m.captureContextBreakdown(ctx, input, opts)
	reservation.startedAt = time.Now()
	source, err := m.inner.Stream(ctx, input, opts...)
	if err != nil {
		endModel()
		providerErr := m.modelError(err)
		settlementErr := m.settle(ctx, reservation, false, providerErr, span)
		finish()
		joined := errors.Join(providerErr, settlementErr)
		span.SetError(joined)
		span.End()
		return nil, joined
	}
	if source == nil {
		endModel()
		nilErr := m.modelError(errors.New("model returned nil stream"))
		nilErr = errors.Join(nilErr, m.settle(ctx, reservation, false, nilErr, span))
		finish()
		span.SetError(nilErr)
		span.End()
		return nil, nilErr
	}
	complete := true
	limit := &modelImageLimit{}
	project := func(msg *schema.Message) (*schema.Message, error) {
		if reservation.firstTokenAt.IsZero() && effectiveMessage(msg) {
			reservation.firstTokenAt = time.Now()
		}
		if m.media != nil {
			return m.media.normalizeProviderOutput(ctx, msg, limit)
		}
		return msg, validateProviderOutput(msg, "")
	}
	settled := make(chan struct{})
	var settlementErr error
	var streamErr error
	var cancelRead func()
	attempt := attemptFrom(ctx)
	if attempt != nil {
		cancelRead = attempt.cancelRead
	}
	mapStreamError := func(err error) error { return attempt.protectPartialOutput(m.modelError(err)) }
	relayed := relayMappedStream(source, func() {
		defer close(settled)
		endModel()
		settlementErr = m.settle(ctx, reservation, complete && ctx.Err() == nil, streamErr, span)
		if span != nil {
			if err := errors.Join(streamErr, settlementErr); err != nil {
				span.SetError(err)
			}
			span.End()
		}
		finish()
	}, project, func(err error) { complete = false; streamErr = err; m.io.recordError(err) }, mapStreamError, cancelRead, reservation.observe)
	// EOF is the native continuation boundary. Release the previous token hold
	// before admitting another request, not in a racing cleanup goroutine.
	return schema.StreamReaderWithConvert(relayed, filterModelPulse, schema.WithOnEOF(func() (any, error) {
		<-settled
		if settlementErr != nil {
			return nil, settlementErr
		}
		return nil, io.EOF
	})), nil
}

// Nested consumers such as skill review intentionally sanitize provider errors.
// Admission/storage failures must also reach the owning run, even if that
// consumer returns a structured failure and the next model call succeeds.
func (m *trackedModel) recordAdmissionFailure(err error) {
	remaining, _ := removeErrorLeaves(err, func(leaf error) bool {
		_, quota := leaf.(*budgetError)
		return quota || leaf == context.Canceled || leaf == context.DeadlineExceeded
	})
	m.io.recordError(remaining)
}

func (m *trackedModel) providerOptions(opts []model.Option) []model.Option {
	result := m.tuning.options(opts)
	// Only visible agent calls may create images. Summarization, memory and
	// other private model calls must never inherit provider-side media tools.
	retry := model.GetImplSpecificOptions(&argumentRetryOptions{}, opts...)
	result = append(result, withResponsesImageGeneration(m.nativeEndpoint && m.media.imageGenerationEnabled() && !retry.imageCompleted))
	if m.nativeEndpoint {
		result = append(result, model.WrapImplSpecificOptFn(func(o *responsesTuning) { o.validateAtDispatch = true }))
	}
	return result
}

const persistenceCleanupTimeout = 15 * time.Second

func (m *trackedModel) settle(ctx context.Context, r *modelReservation, complete bool, cause error, span *telemetry.Span) error {
	finishedAt := time.Now()
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), persistenceCleanupTimeout)
	defer cancel()
	var contextWindow *int
	if m.role && m.nativeEndpoint {
		// Private calls (including role history compaction) use a separate tracked model.
		contextWindow = &m.contextWindow
	}
	// Some compatible endpoints report prompt_cache_hit_tokens separately
	// from the SDK's token details. This never changes the charged total.
	if a := attemptFrom(ctx); a != nil && r.known && r.usage.CachedTokens == 0 {
		if cached := a.reportedCache.Load(); cached != nil && *cached <= r.usage.InputTokens {
			r.usage.CachedTokens = *cached
		}
	}
	u, err := r.settleContext(cleanup, complete, contextWindow)
	var timing *harness.ModelTiming
	if !r.startedAt.IsZero() {
		reason := modelStopReason(errors.Join(cause, ctx.Err()), complete)
		if err != nil {
			reason = "settlement_failed"
		}
		timing = r.timing(ctx, finishedAt, reason)
		timing.Purpose = m.purpose
		traceModelTiming(span, timing, u.ReasoningTokens)
	}
	if err != nil {
		m.io.recordError(err)
		return err
	}
	if ctx.Err() == nil && m.window != nil {
		m.window.record(cleanup, r, complete, cause)
	}
	if err = m.sink.emit(cleanup, harness.RunEvent{Kind: "usage", Usage: &u}); err != nil {
		m.io.recordError(err)
	}
	if timing != nil {
		if scope, ok := durablebudget.ScopeFromContext(ctx); ok {
			timing.RootBudgetID, timing.AttemptID = scope.RootBudgetID, scope.AttemptID
		}
		status := "failed"
		if complete {
			status = "completed"
		}
		if timingErr := m.sink.emit(cleanup, harness.RunEvent{Kind: "model_timing", Status: status, Timing: timing}); timingErr != nil {
			m.io.recordError(timingErr)
			err = errors.Join(err, timingErr)
		}
	}
	return err
}
