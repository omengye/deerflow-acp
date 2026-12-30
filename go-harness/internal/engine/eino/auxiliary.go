package eino

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func auxiliaryReference(configured, purpose string) string {
	get := func(key string) string { return strings.TrimSpace(os.Getenv(key)) }
	// Never inherit a lightweight model for a full-context summary. Retain
	// explicit host overrides for deployments without a desktop selection.
	if configured != "" {
		if purpose == "summary" {
			return ""
		}
		return configured
	}
	if purpose == "summary" {
		return get("DEERFLOW_SUMMARY_MODEL")
	}
	if purpose == "memory" || purpose == "query_rewrite" {
		if ref := get("DEERFLOW_MEMORY_MODEL"); ref != "" {
			return ref
		}
	}
	return get("DEERFLOW_TOOL_MODEL")
}

// Never mutate the main model, grant tools to an auxiliary request, or use
// model names supplied by the conversation. A stale alias falls back locally.
func (e *Engine) auxiliary(ctx context.Context, snap ModelCatalog, main *trackedModel, purpose string) *trackedModel {
	tm := *main
	tm.purpose = purpose
	tm.nativeEndpoint = false
	ref := auxiliaryReference(snap.AuxiliaryModel, purpose)
	if ref == "" || ref == main.modelName || snap.ChatModelInjected {
		return &tm
	}
	if purpose == "summary" && (main.contextWindow == 0 || snap.ContextWindows[ref] < main.contextWindow ||
		snap.Media.SupportsVision(main.modelName) && !snap.Media.SupportsVision(ref) ||
		snap.Media.SupportsAudio(main.modelName) && !snap.Media.SupportsAudio(ref)) {
		return &tm
	}
	route, err := roleModelWith(ctx, e.config, snap, ref, main.modelName, nil)
	if err != nil || route == nil {
		return &tm
	}
	tm.inner, tm.modelName = route, ref
	tm.contextWindow, tm.outputLimits = snap.ContextWindows[ref], snap.ModelOutputLimits[ref]
	tm.tuning = compactionTuningWith(snap, ref)
	tm.circuitKey = providerCircuitKey(snap, ref)
	if tm.media != nil {
		private := *tm.media
		private.model = ref
		private.importer, private.publish = nil, nil
		tm.media = &private
	}
	return &tm
}

// Additional calls must have a distinct, usable destination. In particular
// a failed catalog lookup cannot turn into an extra paid main-model call.
func (e *Engine) optionalAuxiliary(ctx context.Context, snap ModelCatalog, main *trackedModel, purpose string) *trackedModel {
	ref := auxiliaryReference(snap.AuxiliaryModel, purpose)
	if ref == "" || snap.ChatModelInjected || providerCircuitKey(snap, ref) == providerCircuitKey(snap, main.modelName) {
		return nil
	}
	tm := e.auxiliary(ctx, snap, main, purpose)
	if tm.modelName != ref || tm.inner == nil {
		return nil
	}
	return tm
}

func (e *Engine) summaryModels(ctx context.Context, snap ModelCatalog, main *trackedModel) (*trackedModel, summaryRoute) {
	// Alias reuse after a route reload must invalidate the baseline too.
	route := summaryRoute{main: fmt.Sprintf("%x", sha256.Sum256([]byte(newProtocolHistory(snap, main.modelName, "").scope)))}
	if !envDisabled("DEERFLOW_MODEL_GAP_PASS") {
		route.gap = e.optionalAuxiliary(ctx, snap, main, "gap")
	}
	return e.auxiliary(ctx, snap, main, "summary"), route
}
func (m *trackedModel) auxiliaryTimeout() time.Duration {
	switch m.purpose {
	case "query_rewrite":
		return 1500 * time.Millisecond
	case "gap":
		return 4 * time.Second
	case "classification":
		return 15 * time.Second
	case "memory", "summary":
		return 60 * time.Second
	}
	return 0
}

// Only the owning fresh foreground extension assembly can acquire this
// private model. Neither the availability check nor a rewrite grants writes.
type queryModelKey struct{}

func MemoryQueryModel(ctx context.Context) (model.BaseChatModel, string) {
	tm, _ := ctx.Value(queryModelKey{}).(*trackedModel)
	if tm == nil || !tm.optionalRoom(ctx) {
		return nil, ""
	}
	return tm, tm.circuitKey + "/" + tm.modelName
}
func (m *trackedModel) optionalRoom(ctx context.Context) bool {
	b := m.budget
	if b == nil || !b.canOptionalModelCall(ctx, 4096) {
		return false
	}
	if b.ledger != nil {
		snap, err := b.ledger.Snapshot(ctx, b.scope.RootBudgetID)
		return err == nil && (snap.Limits.MaxModelCalls == 0 || snap.ModelCalls+1 < snap.Limits.MaxModelCalls)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.limits.MaxModelCalls == 0 || b.modelCalls+1 < b.limits.MaxModelCalls
}

func (m *trackedModel) boundedGenerate(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	if timeout := m.auxiliaryTimeout(); timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	return retryRejectedModel(ctx, m, func(work context.Context) (*schema.Message, error) { return m.generateAttempt(work, input, opts...) })
}

// AuxiliaryTextGenerate runs a strictly zero-tool single-shot text generation
// on the explicitly configured auxiliary model. It never falls back to the main
// model and returns ok=false when no distinct auxiliary model is configured.
func (e *Engine) AuxiliaryTextGenerate(ctx context.Context, sessionModel, purpose, systemPrompt, userPrompt string, maxTokens int) (string, harness.Usage, bool, error) {
	snap := e.modelSnapshot()
	ref := auxiliaryReference(snap.AuxiliaryModel, purpose)
	if ref == "" || snap.ChatModelInjected {
		return "", harness.Usage{}, false, nil
	}
	if sessionModel == "" {
		sessionModel = snap.Model
	}
	if ref == sessionModel || providerCircuitKey(snap, ref) == providerCircuitKey(snap, sessionModel) {
		return "", harness.Usage{}, false, nil
	}
	route, err := roleModelWith(ctx, e.config, snap, ref, sessionModel, nil)
	if err != nil || route == nil {
		return "", harness.Usage{}, false, err
	}
	if maxTokens <= 0 || maxTokens > 1024 {
		maxTokens = 256
	}
	msg, err := route.Generate(ctx, []*schema.Message{
		schema.SystemMessage(systemPrompt),
		schema.UserMessage(userPrompt),
	}, model.WithMaxTokens(maxTokens))
	if err != nil || msg == nil {
		return "", harness.Usage{}, true, err
	}
	var usage harness.Usage
	if msg.ResponseMeta != nil && msg.ResponseMeta.Usage != nil {
		u := msg.ResponseMeta.Usage
		usage = harness.Usage{
			InputTokens:  int64(u.PromptTokens),
			OutputTokens: int64(u.CompletionTokens),
			TotalTokens:  int64(u.TotalTokens),
		}
	}
	return strings.TrimSpace(msg.Content), usage, true, nil
}
