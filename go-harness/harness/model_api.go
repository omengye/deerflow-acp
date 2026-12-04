package harness

import (
	"fmt"
	"strings"
)

// ModelAPI selects the request protocol independently of the provider and model
// name. Auto preserves the provider's existing protocol.
type ModelAPI string

const (
	ModelAPIAuto            ModelAPI = "auto"
	ModelAPIChatCompletions ModelAPI = "chat_completions"
	ModelAPIResponses       ModelAPI = "responses"
)

func ResolveModelAPI(provider string, configured ModelAPI) (ModelAPI, error) {
	if configured == "" {
		configured = ModelAPIAuto
	}
	switch strings.ToLower(provider) {
	case "", "openai", "openai-compatible":
		switch configured {
		case ModelAPIAuto, ModelAPIChatCompletions:
			return ModelAPIChatCompletions, nil
		case ModelAPIResponses:
			return ModelAPIResponses, nil
		}
	default:
		return "", fmt.Errorf("unsupported model provider %q", provider)
	}
	return "", fmt.Errorf("api must use auto, or chat_completions/responses for an OpenAI-compatible provider")
}

func ValidateModelAPIOptions(provider string, configured ModelAPI, output OutputTokenParameter) error {
	api, err := ResolveModelAPI(provider, configured)
	if err != nil {
		return err
	}
	if api == ModelAPIResponses && output != "" && output != OutputTokensAuto {
		return fmt.Errorf("Responses requires output_token_parameter auto; its output limit uses max_output_tokens")
	}
	return nil
}

func ValidateAudioInput(provider string, configured ModelAPI, enabled bool) error {
	if !enabled {
		return nil
	}
	api, err := ResolveModelAPI(provider, configured)
	if err != nil || api != ModelAPIChatCompletions {
		return fmt.Errorf("supports_audio requires an OpenAI-compatible Chat Completions endpoint")
	}
	return nil
}

func ValidateImageGeneration(provider string, configured ModelAPI, enabled bool) error {
	if !enabled {
		return nil
	}
	api, err := ResolveModelAPI(provider, configured)
	if err != nil || api != ModelAPIResponses {
		return fmt.Errorf("supports_image_generation requires an OpenAI-compatible provider with api responses")
	}
	return nil
}

// CanonicalModelAPI keeps the legacy default absent from host route identities.
// Selecting auto or explicit Chat Completions must not invalidate existing runs.
func CanonicalModelAPI(provider string, configured ModelAPI) (ModelAPI, error) {
	api, err := ResolveModelAPI(provider, configured)
	if err != nil {
		return "", err
	}
	if api == ModelAPIResponses {
		return api, nil
	}
	return "", nil
}
