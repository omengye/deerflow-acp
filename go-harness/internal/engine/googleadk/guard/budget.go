package guard

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/provider"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/genai"
)

func (g *Guard) authorize(ctx context.Context, req harness.PermissionRequest) (harness.PermissionDecision, error) {
	if g.cfg.Ledger != nil {
		ctx = provider.WithReviewAttempt(ctx, func(ctx context.Context, text *provider.Text, name string, req provider.TextRequest) (provider.TextResult, error) {
			m := provider.MeteredText{Text: text, Ledger: g.cfg.Ledger, Scope: g.cfg.Scope, Emit: g.cfg.Emit, Model: name, Purpose: "permission_review"}
			out, err := m.Generate(ctx, req)
			// The reviewer can turn a model outage into ASK. A broken ledger
			// or event sink must still stop dispatch and the entire attempt.
			if err != nil && !provider.OnlyModelFailure(err) && err != context.Canceled && err != context.DeadlineExceeded {
				g.fail(err)
			}
			return out, err
		})
	}
	return g.cfg.Authorize(ctx, req)
}

func (g *Guard) dispatch(ctx context.Context, r budget.Reservation) error {
	if g.cfg.Ledger == nil {
		return nil
	}
	first, err := g.cfg.Ledger.MarkDispatched(ctx, r)
	if err == nil && !first {
		return budget.ErrConflict
	}
	return err
}

func (g *Guard) reserveTool(ctx context.Context, c *call, paused string) error {
	if g.cfg.Ledger == nil {
		return nil
	}
	req := budget.ToolRequest{OperationID: rand.Text(), Digest: c.identity}
	var err error
	if paused == "" {
		c.grant, err = g.cfg.Ledger.ReserveTool(ctx, g.cfg.Scope, req)
	} else {
		c.grant, err = g.cfg.Ledger.ResumeTool(ctx, g.cfg.Scope, req, paused)
	}
	return err
}

func (g *Guard) settleTool(ctx context.Context, c call) error {
	if g.cfg.Ledger == nil {
		return nil
	}
	_, err := g.cfg.Ledger.Settle(ctx, c.grant, budget.Settlement{Complete: true})
	return err
}

type offer struct{ definition, source string }

// BindCompactionRetry attaches a nil-input invocation to the persisted prompt.
// ADK can decline to compact. Require a new summary before issuing another request.
func (g *Guard) BindCompactionRetry(ctx agent.InvocationContext) (*genai.Content, error) {
	if _, err := g.ingress(ctx, nil); err != nil {
		return nil, err
	}
	g.modelMu.Lock()
	// ADK gives summaries independent invocation IDs. Only a new summary
	// persisted since this runner started authorizes the retry.
	g.previousSummaries = make(map[string]bool)
	for ev := range g.native.Events().All() {
		if ev != nil && ev.Actions.Compaction != nil {
			g.previousSummaries[ev.ID] = true
		}
	}
	g.modelMu.Unlock()
	return nil, nil
}

func (g *Guard) beforeModel(ctx agent.Context, req *model.LLMRequest) (*model.LLMResponse, error) {
	if err := g.Err(); err != nil {
		return nil, err
	}
	// Failed event persistence cancels the ADK node while waking its
	// producer. Stop even if the producer observed the wakeup first.
	if err := ctx.Err(); err != nil {
		return nil, g.fail(err)
	}
	g.modelMu.Lock()
	defer g.modelMu.Unlock()
	if g.model != nil {
		return nil, g.fail(budget.ErrConflict)
	}
	if g.previousSummaries != nil {
		tail := g.promptTail()
		for ev := range g.native.Events().All() {
			if ev != nil && ev.ID != "" && !g.previousSummaries[ev.ID] && ev.Actions.Compaction != nil && ev.Actions.Compaction.CompactedContent != nil &&
				tail.count > 0 && ev.Actions.Compaction.EndTimestamp.Before(tail.start) {
				g.previousSummaries = nil
				break
			}
		}
		if g.previousSummaries != nil {
			return nil, g.fail(harness.ErrContextLimit)
		}
	}
	g.definitions.Clear()
	g.arguments.Clear()
	g.mu.Lock()
	g.inlineBytes = 0
	g.mu.Unlock()
	for name, raw := range req.Tools {
		item, ok := raw.(tool.Tool)
		if !ok || item.Name() != name {
			return nil, g.fail(harness.ErrResourcesWaiting)
		}
		definition, err := Definition(item)
		if err != nil {
			return nil, g.fail(err)
		}
		src, err := g.source(ctx, name)
		if err != nil {
			return nil, g.fail(err)
		}
		if src != (Source{}) && src.Definition != definition {
			return nil, g.fail(harness.ErrResourcesWaiting)
		}
		g.definitions.Store(name, offer{definition, sourceKey(src)})
	}
	if g.cfg.PreModel != nil {
		if err := g.cfg.PreModel(req); err != nil {
			return nil, g.fail(err)
		}
	}
	ack, err := g.readSteering(ctx, req)
	if err != nil {
		return nil, g.fail(err)
	}
	if err := g.checkProgress(ctx, req); err != nil {
		return nil, g.fail(err)
	}
	if g.cfg.ACP != nil {
		if err := ack(); err != nil {
			return nil, g.fail(err)
		}
		return g.acpTurn(req)
	}
	if g.cfg.Ledger == nil {
		return nil, g.fail(ack())
	}
	g.injectBudgetAdvice(ctx, req)
	input, output, err := g.cfg.Estimate(req)
	if err != nil {
		return nil, g.fail(err)
	}
	data, err := json.Marshal(req)
	if err != nil {
		return nil, g.fail(err)
	}
	if input < 0 || output < 0 {
		return nil, g.fail(budget.ErrScope)
	}
	if input == 0 && output == 0 {
		input = 1
	}
	if m := g.cfg.Metrics; m != nil && m.Window > 0 {
		left := int64(m.Window-max(16, m.Window/50)) - input
		if left < 1 {
			if g.previousSummaries == nil && g.hasCompactableHistoryLocked() {
				g.localOverflow = true
			}
			return nil, g.fail(harness.ErrContextLimit)
		}
		if int64(output) > left {
			output = int(left)
		}
		// With an unknown model cap the ledger can fall back to the entire
		// remaining run allowance. Bound that fallback by this prompt's space.
		// An unlimited run must still let the provider choose its own cap.
		if output == 0 {
			snap, err := g.cfg.Ledger.Snapshot(ctx, g.cfg.Scope.RootBudgetID)
			if err != nil {
				return nil, g.fail(err)
			}
			if snap.Limits.MaxTokens > 0 {
				output = int(left)
			}
		}
	}
	if m := g.cfg.Metrics; m != nil {
		probe, after, ok := m.Breaker.Allow(m.CircuitKey)
		if !ok {
			return nil, g.fail(&harness.ProviderCircuitOpenError{Model: m.Model, RetryAfter: after})
		}
		g.probe = probe
	}
	g.request = budget.ModelRequest{OperationID: rand.Text(), Digest: digest(data), InputTokens: input, MaxOutputTokens: output}
	r, err := g.cfg.Ledger.ReserveModel(ctx, g.cfg.Scope, g.request)
	if err != nil {
		g.releaseProbe()
		return nil, g.fail(err)
	}
	if r.MaxOutputTokens > 0 && r.MaxOutputTokens <= math.MaxInt32 {
		if req.Config == nil {
			req.Config = &genai.GenerateContentConfig{}
		}
		req.Config.MaxOutputTokens = int32(r.MaxOutputTokens)
	}
	g.model = &r
	g.modelErr = nil
	if g.cfg.Metrics != nil {
		g.observation.Start(req, func(name string) bool {
			raw, ok := g.definitions.Load(name)
			return ok && raw.(offer).source != sourceKey(Source{})
		})
	}
	if err := g.dispatch(ctx, r); err != nil {
		return nil, g.fail(err)
	}
	return nil, g.fail(ack())
}

// injectBudgetAdvice appends a transient wrap-up reminder when an explicitly
// configured root token budget has <= 25% remaining. Never persisted in history.
func (g *Guard) injectBudgetAdvice(ctx context.Context, req *model.LLMRequest) {
	if g.cfg.Ledger == nil || req == nil {
		return
	}
	snap, err := g.cfg.Ledger.Snapshot(ctx, g.cfg.Scope.RootBudgetID)
	if err != nil || snap.Limits.MaxTokens <= 0 {
		return
	}
	remaining := snap.Limits.MaxTokens - snap.SpentTokens - snap.HeldTokens
	if remaining <= 0 || remaining > snap.Limits.MaxTokens/4 {
		return
	}
	note := fmt.Sprintf("The host's explicitly configured task token budget is nearly spent: %d of %d tokens remain, shared with all delegated agents. Replayed input context also counts toward this budget. Prefer completing the current task with the available findings and giving a concise answer. Explain any unfinished work; avoid starting additional broad exploration or delegation.", remaining, snap.Limits.MaxTokens)
	req.Contents = append(req.Contents, genai.NewContentFromText(note, genai.RoleUser))
}

func (g *Guard) afterModel(ctx agent.Context, resp *model.LLMResponse, err error) (*model.LLMResponse, error) {
	if err != nil || resp == nil {
		return nil, err
	}
	if err := g.sealSecrets(resp); err != nil {
		return nil, g.fail(err)
	}
	if g.cfg.Ledger == nil || g.cfg.ACP != nil {
		return nil, nil
	}
	g.modelMu.Lock()
	defer g.modelMu.Unlock()
	if g.cfg.Metrics != nil {
		g.observation.Progress(resp)
	}
	if resp.Partial {
		return nil, nil
	}
	if g.model == nil {
		return nil, g.fail(budget.ErrConflict)
	}
	u := resp.UsageMetadata
	var settlement budget.Settlement
	if u != nil {
		settlement.Usage = harness.Usage{
			InputTokens: int64(u.PromptTokenCount), OutputTokens: int64(u.CandidatesTokenCount) + int64(u.ThoughtsTokenCount), TotalTokens: int64(u.TotalTokenCount),
			CachedTokens: int64(u.CachedContentTokenCount), ReasoningTokens: int64(u.ThoughtsTokenCount),
		}
		settlement.Complete = settlement.Usage.TotalTokens > 0 || settlement.Usage.InputTokens+settlement.Usage.OutputTokens > 0
	}
	var cause error
	if g.cfg.Metrics != nil {
		settlement.ContextWindow = &g.cfg.Metrics.Window
		cause = ctx.Err()
		if cause == nil && resp.ErrorCode == "" && !resp.Interrupted && resp.FinishReason != "" && resp.FinishReason != genai.FinishReasonUnspecified {
			g.cfg.Metrics.Breaker.RecordSuccess(g.cfg.Metrics.CircuitKey)
			g.probe = false
		} else {
			g.releaseProbe()
		}
	}
	return nil, g.fail(g.settleModel(ctx, settlement, resp, cause))
}

// settleModel runs once per dispatched HTTP attempt, including admitted
// retries. The runner emits provider-reported usage on the terminal event.
// Failures and providers without counters have no such event.
func (g *Guard) settleModel(ctx context.Context, s budget.Settlement, resp *model.LLMResponse, cause error) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	r := *g.model
	g.model = nil
	if !s.Complete && s.Usage == (harness.Usage{}) {
		s.Usage.InputTokens = r.InputTokens
		s.Usage.Estimated = true
	}
	u, err := g.cfg.Ledger.Settle(cleanup, r, s)
	if err != nil {
		return err
	}
	g.cfg.Metrics.RecordWindow(cleanup, r, u, cause)
	emit := func(e harness.RunEvent) error {
		e.SessionID, e.RunID = g.cfg.SessionID, g.cfg.RunID
		return g.cfg.Emit(cleanup, e)
	}
	if u.Estimated {
		err = emit(harness.RunEvent{Kind: "usage", Usage: &u})
	}
	for _, event := range g.observation.Finish(g.cfg.Metrics, r, u, resp, cause) {
		err = errors.Join(err, emit(event))
	}
	return err
}

func (g *Guard) modelFailed(err error) {
	g.modelMu.Lock()
	defer g.modelMu.Unlock()
	g.modelErr = err
}

func (g *Guard) releaseProbe() {
	if g.probe {
		m := g.cfg.Metrics
		m.Breaker.ReleaseProbe(m.CircuitKey)
		g.probe = false
	}
}

// The Runner can leave without an AfterModel callback on stream failure.
// Let the existing ledger conservatively settle the outstanding reservation.
func (g *Guard) finishModel(ctx agent.InvocationContext) {
	g.arguments.Clear()
	g.modelMu.Lock()
	defer g.modelMu.Unlock()
	defer g.releaseProbe()
	if g.model != nil {
		cause := g.modelErr
		if ctx.Err() != nil {
			cause = ctx.Err()
		}
		if cause == nil {
			cause = harness.ErrModelResponseInvalid
		}
		if m := g.cfg.Metrics; m != nil && (errors.Is(cause, harness.ErrModelUnavailable) || errors.Is(cause, harness.ErrModelRateLimited)) {
			m.Breaker.RecordFailure(m.CircuitKey)
			g.probe = false
		}
		g.fail(g.settleModel(ctx, budget.Settlement{}, nil, cause))
	}
}

// Retry only a rejected transport, never a runner or a tool. The SDK
// middleware certifies that no successful response stream was handed out.
func (g *Guard) retryModel(ctx context.Context, status, attempt, limit int, delay time.Duration) (int, error) {
	g.modelMu.Lock()
	defer g.modelMu.Unlock()
	if g.model == nil {
		return 0, g.fail(budget.ErrConflict)
	}
	cause := harness.ErrModelUnavailable
	if status == 429 {
		cause = harness.ErrModelRateLimited
	}
	if err := g.settleModel(ctx, budget.Settlement{}, nil, cause); err != nil {
		return 0, g.fail(err)
	}
	notify := func(ctx context.Context, retry *harness.ModelRetry) error {
		return g.cfg.Emit(ctx, harness.RunEvent{SessionID: g.cfg.SessionID, RunID: g.cfg.RunID, Kind: "model_retry", ModelRetry: retry})
	}
	if err := notify(ctx, &harness.ModelRetry{StatusCode: status, Attempt: attempt, Limit: limit, RetryAtMs: time.Now().Add(delay).UnixMilli()}); err != nil {
		return 0, g.fail(err)
	}
	var resumeSlot func(context.Context) error
	if g.cfg.PauseModelSlot != nil {
		var err error
		resumeSlot, err = g.cfg.PauseModelSlot(ctx)
		if err != nil {
			return 0, g.fail(err)
		}
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
	if err := notify(context.WithoutCancel(ctx), &harness.ModelRetry{}); err != nil {
		return 0, g.fail(err)
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if resumeSlot != nil {
		if err := resumeSlot(ctx); err != nil {
			return 0, g.fail(err)
		}
	}
	g.request.OperationID = rand.Text()
	r, err := g.cfg.Ledger.ReserveModel(ctx, g.cfg.Scope, g.request)
	if err != nil {
		return 0, g.fail(err)
	}
	g.model = &r
	g.observation.Restart()
	if err = g.dispatch(ctx, r); err != nil {
		return 0, g.fail(err)
	}
	return r.MaxOutputTokens, nil
}
