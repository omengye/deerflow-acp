package eino

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sync/atomic"

	"github.com/cloudwego/eino/components/model"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/agents"
	"github.com/omengye/deerflow-acp/go-harness/internal/network"
)

// ModelCatalog holds the hot-reloadable model routing, capabilities, and role bindings
// captured once per attempt by an active foreground or background run.
type ModelCatalog struct {
	ProviderOwnsKey       bool
	API                   harness.ModelAPI
	Provider              string
	APIKey                string
	BaseURL               string
	Model                 string
	OutputTokenParameter  harness.OutputTokenParameter
	ModelRoutes           map[string]harness.ModelRoute
	AuxiliaryModel        string
	ModelReasoningEfforts map[string][]string
	ModelThinking         map[string]harness.ThinkingConfig
	ModelOutputLimits     map[string]harness.ModelOutputLimits
	Models                []harness.ConfigValue
	Media                 harness.MediaConfig
	ContextWindows        map[string]int
	Network               harness.NetworkConfig
	ChatModelInjected     bool
	DefaultModel          model.ToolCallingChatModel
	Subagents             *harness.SubagentsConfig
	DisableSubAgent       bool
	Roles                 *agents.Registry
}

func (e *Engine) modelSnapshot() ModelCatalog {
	if e.models != nil {
		if snap := e.models.Load(); snap != nil {
			out := *snap
			if e.roleOverride {
				out.Subagents = e.config.Subagents
				out.Roles = e.roles
				out.DisableSubAgent = e.config.DisableSubAgent
			}
			return out
		}
	}
	return ModelCatalog{
		ProviderOwnsKey:       e.config.ProviderOwnsKey,
		API:                   e.config.API,
		Provider:              e.config.Provider,
		APIKey:                e.config.APIKey,
		BaseURL:               e.config.BaseURL,
		Model:                 e.config.Model,
		OutputTokenParameter:  e.config.OutputTokenParameter,
		ModelRoutes:           e.config.ModelRoutes,
		AuxiliaryModel:        e.config.AuxiliaryModel,
		ModelReasoningEfforts: e.config.ModelReasoningEfforts,
		ModelThinking:         e.config.ModelThinking,
		ModelOutputLimits:     e.config.ModelOutputLimits,
		Models:                e.config.Models,
		Media:                 e.config.Media,
		ContextWindows:        e.config.ContextWindows,
		Network:               e.config.Network,
		ChatModelInjected:     e.config.ChatModel != nil,
		DefaultModel:          e.model,
		Subagents:             e.config.Subagents,
		DisableSubAgent:       e.config.DisableSubAgent,
		Roles:                 e.roles,
	}
}

func normalizeModelCatalog(ctx context.Context, cfg Config, chatModelOverride model.ToolCallingChatModel) (ModelCatalog, error) {
	if err := network.Validate(cfg.Network); err != nil {
		return ModelCatalog{}, err
	}
	netCfg := network.Clone(cfg.Network)

	media := harness.MediaConfig{
		AudioModels:           slices.Clone(cfg.Media.AudioModels),
		VisionModels:          slices.Clone(cfg.Media.VisionModels),
		ImageGenerationModels: slices.Clone(cfg.Media.ImageGenerationModels),
	}
	contextWindows := maps.Clone(cfg.ContextWindows)
	routes := maps.Clone(cfg.ModelRoutes)

	if chatModelOverride == nil {
		if err := harness.ValidateModelAPIOptions(cfg.Provider, cfg.API, cfg.OutputTokenParameter); err != nil {
			return ModelCatalog{}, err
		}
	}
	api := contractModelAPI(cfg.API)

	for name, route := range routes {
		if err := harness.ValidateModelAPIOptions(route.Provider, route.API, route.OutputTokenParameter); err != nil {
			return ModelCatalog{}, err
		}
		route.API = contractModelAPI(route.API)
		routes[name] = route
		if _, err := harness.ResolveOutputTokenParameter(route.Provider, route.BaseURL, route.OutputTokenParameter); err != nil {
			return ModelCatalog{}, err
		}
	}
	for _, name := range media.AudioModels {
		provider, mapi := cfg.Provider, api
		if route, ok := routes[name]; ok {
			provider, mapi = route.Provider, route.API
		}
		if err := harness.ValidateAudioInput(provider, mapi, true); err != nil {
			return ModelCatalog{}, fmt.Errorf("model %q: %w", name, err)
		}
	}
	for _, name := range media.ImageGenerationModels {
		provider, mapi := cfg.Provider, api
		if route, ok := routes[name]; ok {
			provider, mapi = route.Provider, route.API
		}
		if err := harness.ValidateImageGeneration(provider, mapi, true); err != nil {
			return ModelCatalog{}, fmt.Errorf("model %q: %w", name, err)
		}
	}

	outputLimits := maps.Clone(cfg.ModelOutputLimits)
	for name, output := range outputLimits {
		if err := output.Validate(); err != nil {
			return ModelCatalog{}, fmt.Errorf("model %q: %w", name, err)
		}
	}

	thinkingCfg := maps.Clone(cfg.ModelThinking)
	for name, thinking := range thinkingCfg {
		provider := cfg.Provider
		if route, ok := routes[name]; ok {
			provider = route.Provider
		}
		if err := thinking.Validate(provider, cfg.ModelReasoningEfforts[name]); err != nil {
			return ModelCatalog{}, fmt.Errorf("model %q: %w", name, err)
		}
		if thinking.Parameter == "" {
			delete(thinkingCfg, name)
		}
	}

	efforts := maps.Clone(cfg.ModelReasoningEfforts)
	for name, items := range efforts {
		provider := cfg.Provider
		if route, ok := routes[name]; ok {
			provider = route.Provider
		}
		if err := harness.ValidateReasoningEfforts(provider, items); err != nil {
			return ModelCatalog{}, err
		}
		efforts[name] = append([]string(nil), items...)
	}

	models := append([]harness.ConfigValue(nil), cfg.Models...)
	for name, size := range contextWindows {
		if name == "" || size <= 0 {
			return ModelCatalog{}, fmt.Errorf("%w: invalid context window for model %q", harness.ErrInvalidInput, name)
		}
	}

	defaultModel := chatModelOverride
	if defaultModel == nil {
		buildCfg := cfg
		buildCfg.Network = netCfg
		buildCfg.API = api
		var err error
		defaultModel, err = newModel(ctx, buildCfg, cfg.Model)
		if err != nil {
			return ModelCatalog{}, err
		}
	}

	subagents := cfg.Subagents
	if subagents == nil {
		subagents = &harness.SubagentsConfig{}
	}
	data, err := json.Marshal(subagents)
	if err != nil {
		return ModelCatalog{}, err
	}
	var pinned harness.SubagentsConfig
	if err = json.Unmarshal(data, &pinned); err != nil {
		return ModelCatalog{}, err
	}
	agents.DiscardLegacyTurnLimits(&pinned)
	validModels := map[string]bool{cfg.Model: true}
	for _, choice := range models {
		validModels[choice.Value] = true
	}
	for name := range routes {
		validModels[name] = true
	}
	roles, err := agents.New(pinned, validModels)
	if err != nil {
		return ModelCatalog{}, err
	}
	providers := map[string]string{cfg.Model: cfg.Provider}
	for _, choice := range models {
		providers[choice.Value] = cfg.Provider
	}
	if chatModelOverride != nil {
		providers[cfg.Model] = "injected"
	}
	for name, route := range routes {
		providers[name] = route.Provider
	}
	if err = pinned.ValidateModelOptions(providers); err != nil {
		return ModelCatalog{}, err
	}
	disableSubagent := cfg.DisableSubAgent
	if pinned.Enabled != nil && !*pinned.Enabled {
		disableSubagent = true
	}

	return ModelCatalog{
		ProviderOwnsKey:       cfg.ProviderOwnsKey,
		API:                   api,
		Provider:              cfg.Provider,
		APIKey:                cfg.APIKey,
		BaseURL:               cfg.BaseURL,
		Model:                 cfg.Model,
		OutputTokenParameter:  cfg.OutputTokenParameter,
		ModelRoutes:           routes,
		AuxiliaryModel:        cfg.AuxiliaryModel,
		ModelReasoningEfforts: efforts,
		ModelThinking:         thinkingCfg,
		ModelOutputLimits:     outputLimits,
		Models:                models,
		Media:                 media,
		ContextWindows:        contextWindows,
		Network:               netCfg,
		ChatModelInjected:     chatModelOverride != nil,
		DefaultModel:          defaultModel,
		Subagents:             &pinned,
		DisableSubAgent:       disableSubagent,
		Roles:                 roles,
	}, nil
}

// ReloadModels validates the updated model catalog and swaps the atomic snapshot
// without interrupting active in-flight runs.
func (e *Engine) ReloadModels(ctx context.Context, next Config) error {
	if e.models == nil {
		e.models = &atomic.Pointer[ModelCatalog]{}
	}
	var override model.ToolCallingChatModel
	if e.config.ChatModel != nil && (next.Model == "" || next.Model == e.config.Model) {
		override = e.model
	}
	catalog, err := normalizeModelCatalog(ctx, next, override)
	if err != nil {
		return err
	}
	e.models.Store(&catalog)
	return nil
}
