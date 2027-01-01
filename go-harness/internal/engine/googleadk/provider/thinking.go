package provider

import (
	"fmt"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/openai/openai-go/v3/option"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model/openaimodel"
	"google.golang.org/genai"
)

func tune(cfg *openaimodel.ClientConfig, a *llmagent.Config, provider string, sess harness.Session, thinking harness.ThinkingConfig, efforts []string) error {
	if err := harness.ValidateReasoningEfforts(provider, efforts); err != nil {
		return fmt.Errorf("%w: %v", harness.ErrInvalidInput, err)
	}
	if err := thinking.Validate(provider, efforts); err != nil {
		return fmt.Errorf("%w: %v", harness.ErrInvalidInput, err)
	}
	mode, effort := sess.ThinkingMode, sess.ReasoningEffort
	if err := thinking.ValidateSelection(mode, effort); err != nil {
		return fmt.Errorf("%w: %v", harness.ErrInvalidInput, err)
	}
	if !harness.ReasoningEffortAllowed(efforts, effort) {
		return invalid("reasoning effort is not configured for this model")
	}
	if mode == "on" || mode == "off" {
		enabled := mode == "on"
		switch thinking.Parameter {
		case "enable_thinking":
			cfg.Options = append(cfg.Options, option.WithJSONSet("enable_thinking", enabled))
		case "thinking_type":
			kind := "disabled"
			if enabled {
				kind = "enabled"
			}
			cfg.Options = append(cfg.Options, option.WithJSONSet("thinking.type", kind))
		case "reasoning_effort":
			if !enabled {
				effort = "none"
			}
		}
	}
	if effort == "" || effort == "default" {
		return nil
	}
	// The ADK connector translates native levels for either protocol. Only
	// provider-specific levels outside genai's enum require an SDK option.
	if effort == "xhigh" || effort == "max" {
		field := "reasoning_effort"
		if cfg.API == openaimodel.APIResponses {
			field = "reasoning.effort"
		}
		cfg.Options = append(cfg.Options, option.WithJSONSet(field, effort))
		return nil
	}
	var config genai.GenerateContentConfig
	if a.GenerateContentConfig != nil {
		config = *a.GenerateContentConfig
	}
	tc := &genai.ThinkingConfig{}
	if config.ThinkingConfig != nil {
		tc.IncludeThoughts = config.ThinkingConfig.IncludeThoughts
	}
	if effort == "none" {
		tc.ThinkingBudget = new(int32)
	} else {
		tc.ThinkingLevel = genai.ThinkingLevel(strings.ToUpper(effort))
	}
	config.ThinkingConfig = tc
	a.GenerateContentConfig = &config
	return nil
}
