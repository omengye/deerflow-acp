package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/circuitbreaker"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/provider"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/session/compaction"
)

// Admission is the route and policy snapshot used by ADK. It contains no provider client or agent state.
type Admission struct {
	Route       harness.ModelRoute
	Media       harness.MediaConfig
	Thinking    harness.ThinkingConfig
	Efforts     []string
	OutputLimit int
	Instruction string
	Policy      harness.ToolPolicy
	catalog     ModelCatalog
}

// Admit reads the same hot-reload generation for role checks and routing.
func (e *Engine) Admit(req *harness.RunRequest) (Admission, error) {
	snap := e.modelSnapshot()
	if req.Session.Team != nil || req.Session.Role != "" {
		var err error
		e, _, err = e.withSessionRole(snap, req)
		if err != nil {
			return Admission{}, err
		}
	}
	name := req.Session.Model
	if name == "" {
		name = snap.Model
	}
	r := harness.ModelRoute{ProviderOwnsKey: snap.ProviderOwnsKey, Provider: snap.Provider, API: snap.API, Model: name, APIKey: snap.APIKey, BaseURL: snap.BaseURL, OutputTokenParameter: snap.OutputTokenParameter, Network: snap.Network}
	if route, ok := snap.ModelRoutes[name]; ok {
		r = route
		if r.Model == "" {
			r.Model = name
		}
		r.Network = snap.Network
	} else if name != snap.Model && snap.ModelRoutes != nil {
		return Admission{}, fmt.Errorf("%w: session model is not configured", harness.ErrInvalidInput)
	}
	return Admission{Route: r, Media: snap.Media, Thinking: snap.ModelThinking[name], Efforts: snap.ModelReasoningEfforts[name], OutputLimit: snap.ModelOutputLimits[name].Effective(), Instruction: e.config.Instruction, Policy: e.config.ToolPolicy, catalog: snap}, nil
}

// ADKBindings belong to a single host attempt. Cleanup joins all auxiliary
// I/O before the host commits any checkpoint or terminal transaction.
type ADKBindings struct {
	Metrics     *provider.Metrics
	Compaction  *compaction.Config
	messages    int
	PostRun     func(context.Context, string) error
	Cleanup     func() error
	BeforeModel []llmagent.BeforeModelCallback
}

func adkForeground(ctx context.Context, req harness.RunRequest) bool {
	source := interaction.FromContext(ctx)
	return (source == nil || source.InputSource == nil) && !req.Session.Coordinates() && !req.Session.TeamControlled() && !IsDelegatedToolContext(ctx)
}

// ADKExtensions exposes a query-rewrite capability only for the duration
// of fresh foreground memory selection. Pinned, delegated and background
// requests reuse their host context without an additional model call.
func (e *Engine) ADKExtensions(ctx context.Context, req harness.RunRequest, a Admission, pinned json.RawMessage, emit harness.EventHandler, factory func(context.Context, harness.RunRequest, json.RawMessage) (RunExtensions, error)) (RunExtensions, error) {
	if factory == nil {
		return RunExtensions{}, nil
	}
	if ctx.Value(queryModelKey{}) != nil {
		ctx = context.WithValue(ctx, queryModelKey{}, (*textCall)(nil))
	}
	snap := a.catalog
	main := req.Session.Model
	if main == "" {
		main = snap.Model
	}
	ref := auxiliaryReference(snap.AuxiliaryModel, "query_rewrite")
	if len(pinned) > 0 || !adkForeground(ctx, req) || req.Session.Role != "" || envDisabled("DEERFLOW_MEMORY_QUERY_REWRITE") || ref == "" || providerCircuitKey(snap, ref) == providerCircuitKey(snap, main) {
		return factory(ctx, req, pinned)
	}
	route, err := textRoute(snap, ref)
	if err != nil {
		return factory(ctx, req, pinned)
	}
	b, err := e.newBudget(ctx, req)
	if err != nil {
		return RunExtensions{}, err
	}
	work := newRunIO(ctx)
	sink := &eventSink{request: req, callback: emit}
	// An unavailable optional route leaves local retrieval enabled. Never
	// fall back to a paid rewrite on the main model.
	tm, err := e.adkText(ctx, snap, ref, route, "query_rewrite", work, b, sink)
	if err == nil {
		ctx = context.WithValue(ctx, queryModelKey{}, tm)
	}
	ext, err := factory(ctx, req, pinned)
	work.closeAndWait()
	return ext, errors.Join(err, work.failure(), sink.failure())
}

// Text work shares the host attempt's ledger and cancellation lifecycle.
// ADK's connector owns request generation and response decoding.
type textCall struct {
	provider.MeteredText
	key     string
	limit   int
	work    *runIO
	breaker *circuitbreaker.Registry
}

func (m *textCall) optionalRoom(ctx context.Context) bool {
	snap, err := m.Ledger.Snapshot(ctx, m.Scope.RootBudgetID)
	return err == nil && canSpend(snap, 4096) && (snap.Limits.MaxModelCalls == 0 || snap.ModelCalls+1 < snap.Limits.MaxModelCalls)
}

func (m *textCall) Generate(ctx context.Context, req provider.TextRequest) (provider.TextResult, error) {
	ctx, end, err := m.work.begin(ctx)
	if err != nil {
		return provider.TextResult{}, err
	}
	defer end()
	if m.limit > 0 && req.MaxOutputTokens > m.limit {
		req.MaxOutputTokens = m.limit
	}
	probe, after, ok := m.breaker.Allow(m.key)
	if !ok {
		return provider.TextResult{}, &harness.ProviderCircuitOpenError{Model: m.Model, RetryAfter: after}
	}
	answer, err := m.MeteredText.Generate(ctx, req)
	if err == nil {
		m.breaker.RecordSuccess(m.key)
	} else if errors.Is(err, harness.ErrModelUnavailable) || errors.Is(err, harness.ErrModelRateLimited) {
		m.breaker.RecordFailure(m.key)
	} else if probe {
		m.breaker.ReleaseProbe(m.key)
	}
	var persistence *budget.PersistenceError
	if errors.As(err, &persistence) || errors.Is(err, budget.ErrConflict) || errors.Is(err, budget.ErrScope) {
		m.work.recordError(err)
	}
	return answer, err
}

func (e *Engine) adkText(ctx context.Context, snap ModelCatalog, name string, route harness.ModelRoute, purpose string, work *runIO, b *runBudget, sink *eventSink) (*textCall, error) {
	text, err := provider.NewReviewText(ctx, route, snap.ModelThinking[name])
	if err != nil {
		return nil, err
	}
	return &textCall{MeteredText: provider.MeteredText{Text: text, Ledger: b.ledger, Scope: b.scope, Emit: sink.emit, Model: name, Purpose: purpose}, key: providerCircuitKey(snap, name), limit: snap.ModelOutputLimits[name].Effective(), work: work, breaker: e.breaker}, nil
}

// BindADK keeps optional text work on the same durable root and purpose-
// specific route. Never pass private foreground model closures to delegates.
func (e *Engine) BindADK(ctx context.Context, req harness.RunRequest, admission Admission, ext RunExtensions, emit harness.EventHandler) (ADKBindings, error) {
	var out ADKBindings
	snap := admission.catalog
	main := req.Session.Model
	if main == "" {
		main = snap.Model
	}
	window, observation := e.effectiveWindow(ctx, snap, main)
	out.Metrics = &provider.Metrics{Window: window, Breaker: e.breaker, CircuitKey: providerCircuitKey(snap, main), Model: main}
	if observation != nil {
		out.Metrics.ObserveWindow = func(ctx context.Context, n int64, accepted bool) {
			if accepted && n <= observation.high.Load() {
				return
			}
			bounded, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
			defer cancel()
			if err := observation.store.ObserveWindow(bounded, observation.key, n, accepted); err == nil && accepted {
				observation.high.Store(n)
			}
		}
	}
	out.BeforeModel = ext.BeforeModel
	foreground := adkForeground(ctx, req)
	if !e.config.Compaction.Enabled && (!foreground || ext.BindToolModel == nil && ext.PostRunFactory == nil) {
		return out, nil
	}
	budget, err := e.newBudget(ctx, req)
	if err != nil {
		return out, err
	}
	work := newRunIO(ctx)
	sink := &eventSink{request: req, callback: emit}
	out.Cleanup = func() error { work.closeAndWait(); return errors.Join(work.failure(), sink.failure()) }
	metered := func(purpose string) (*textCall, error) {
		name, route := main, admission.Route
		if ref := auxiliaryReference(snap.AuxiliaryModel, purpose); ref != "" && ref != main && (purpose != "summary" || snap.ContextWindows[main] > 0 && snap.ContextWindows[ref] >= snap.ContextWindows[main]) {
			if selected, err := textRoute(snap, ref); err == nil {
				name, route = ref, selected
			}
		}
		return e.adkText(ctx, snap, name, route, purpose, work, budget, sink)
	}
	if e.config.Compaction.Enabled {
		summary, err := metered("summary")
		if err != nil {
			return out, err
		}
		summaryWindow := snap.ContextWindows[summary.Model]
		if summaryWindow == 0 {
			summaryWindow = window
		}
		config := windowCompaction(e.config.Compaction, window, admission.OutputLimit)
		out.Metrics.Threshold = int64(config.ContextTokens)
		if err := out.configureCompaction(config, summary, summaryWindow); err != nil {
			return out, err
		}
	}
	if !foreground {
		return out, nil
	}
	if ext.BindToolModel != nil {
		model, err := metered("classification")
		if err != nil {
			return out, err
		}
		ext.BindToolModel(model)
	}
	if ext.PostRunFactory != nil {
		model, err := metered("memory")
		if err != nil {
			return out, err
		}
		post, err := ext.PostRunFactory(ctx, model)
		if err != nil {
			return out, err
		}
		if post != nil {
			out.PostRun = func(ctx context.Context, answer string) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				if answer == "" {
					return nil
				}
				return post(ctx, answer, budget.canOptionalModelCall(ctx, 2048))
			}
		}
	}
	return out, nil
}
