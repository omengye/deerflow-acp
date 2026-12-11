package eino

import (
	"strings"

	"github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/components/model"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/agents"
)

// Provider options are attached at the last model boundary after the shared
// budget grants an output cap. They cannot override that grant with a larger
// max_completion_tokens.
type roleModelTuning struct {
	api         harness.ModelAPI
	provider    string
	effort      string
	extraFields map[string]any
}

func (e *Engine) roleTuning(spec agents.Spec) (*roleModelTuning, error) {
	return roleTuningWith(e.modelSnapshot(), spec)
}

func roleTuningWith(snap ModelCatalog, spec agents.Spec) (*roleModelTuning, error) {
	provider := strings.ToLower(snap.Provider)
	api := snap.API
	if spec.Model == snap.Model && snap.ChatModelInjected {
		provider = "injected"
	}
	if route, ok := snap.ModelRoutes[spec.Model]; ok {
		provider = strings.ToLower(route.Provider)
		api = route.API
	}
	cfg := harness.AgentConfig{ReasoningEffort: spec.ReasoningEffort}
	if err := cfg.ValidateModelOptions(provider); err != nil {
		return nil, err
	}
	if spec.ReasoningEffort == "" {
		return nil, nil
	}
	return &roleModelTuning{api: api, provider: provider, effort: spec.ReasoningEffort}, nil
}

func (t *roleModelTuning) options(opts []model.Option) []model.Option {
	if t == nil {
		return opts
	}
	result := append([]model.Option(nil), opts...)
	switch t.provider {
	case "", "openai", "openai-compatible":
		if t.api == harness.ModelAPIResponses {
			return append(result, withResponsesTuning(t.effort, t.extraFields))
		}
		if len(t.extraFields) > 0 {
			result = append(result, openai.WithExtraFields(t.extraFields))
		}
		if t.effort != "" {
			result = append(result, openai.WithReasoningEffort(openai.ReasoningEffortLevel(t.effort)))
		}
	}
	return result
}
