package host

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/provider"
	"google.golang.org/genai"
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
func envDisabled(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "0", "false", "off":
		return true
	}
	return false
}

// Only the owning fresh foreground extension assembly can acquire this
// private model. Neither the availability check nor a rewrite grants writes.
type queryModelKey struct{}

func MemoryQueryModel(ctx context.Context) (TextModel, string) {
	m, _ := ctx.Value(queryModelKey{}).(*textCall)
	if m == nil || !m.optionalRoom(ctx) {
		return nil, ""
	}
	return m, m.key + "/" + m.Model
}

// AuxiliaryTextGenerate runs a strictly zero-tool single-shot text generation
// on the explicitly configured auxiliary model. It never falls back to the main
// model and returns ok=false when no distinct auxiliary model is configured.
func (e *Engine) AuxiliaryTextGenerate(ctx context.Context, sessionModel, purpose, systemPrompt, userPrompt string, maxTokens int) (string, harness.Usage, bool, error) {
	snap := e.modelSnapshot()
	ref := auxiliaryReference(snap.AuxiliaryModel, purpose)
	if ref == "" {
		return "", harness.Usage{}, false, nil
	}
	if sessionModel == "" {
		sessionModel = snap.Model
	}
	if ref == sessionModel || providerCircuitKey(snap, ref) == providerCircuitKey(snap, sessionModel) {
		return "", harness.Usage{}, false, nil
	}
	route, err := textRoute(snap, ref)
	if err != nil {
		return "", harness.Usage{}, false, err
	}
	text, err := provider.NewText(ctx, route)
	if err != nil {
		return "", harness.Usage{}, false, err
	}
	if maxTokens <= 0 || maxTokens > 1024 {
		maxTokens = 256
	}
	if cap := snap.ModelOutputLimits[ref].Effective(); cap > 0 {
		maxTokens = min(maxTokens, cap)
	}
	msg, err := text.Generate(ctx, provider.TextRequest{System: systemPrompt, User: userPrompt, MaxOutputTokens: maxTokens})
	var usage harness.Usage
	if msg.Usage != nil {
		usage = *msg.Usage
	}
	if err != nil {
		return "", usage, true, err
	}
	if msg.Finish != genai.FinishReasonStop {
		return "", usage, true, harness.ErrModelResponseInvalid
	}
	return strings.TrimSpace(msg.Text), usage, true, nil
}

func textRoute(snap ModelCatalog, ref string) (harness.ModelRoute, error) {
	route, ok := snap.ModelRoutes[ref]
	if !ok {
		allowed := ref == snap.Model
		if snap.ModelRoutes == nil {
			for _, choice := range snap.Models {
				if choice.Value == ref {
					allowed = true
					break
				}
			}
		}
		if !allowed {
			return harness.ModelRoute{}, fmt.Errorf("%w: role model %q is not configured", harness.ErrInvalidInput, ref)
		}
		route = harness.ModelRoute{Provider: snap.Provider, API: snap.API, APIKey: snap.APIKey, BaseURL: snap.BaseURL, Model: ref, OutputTokenParameter: snap.OutputTokenParameter}
	}
	route.Network = snap.Network
	if route.Model == "" {
		route.Model = ref
	}
	return route, nil
}
