package harness

import "fmt"

// ModelOutputLimits is host-owned configuration for one model route. The
// requested allowance includes reasoning where the provider counts it as
// output. A zero allowance uses the advertised service limit. If both are
// zero, the provider chooses its default.
type ModelOutputLimits struct {
	MaxOutputTokens          int `json:"maxOutputTokens,omitempty"`
	MaxSupportedOutputTokens int `json:"maxSupportedOutputTokens,omitempty"`
}

func (l ModelOutputLimits) Validate() error {
	if l.MaxOutputTokens < 0 || l.MaxOutputTokens > 1<<30 || l.MaxSupportedOutputTokens < 0 || l.MaxSupportedOutputTokens > 1<<30 {
		return fmt.Errorf("model output token limits must be between 0 and %d", 1<<30)
	}
	if l.MaxSupportedOutputTokens > 0 && l.MaxOutputTokens > l.MaxSupportedOutputTokens {
		return fmt.Errorf("max_output_tokens (%d) exceeds this model service's max_supported_output_tokens (%d)", l.MaxOutputTokens, l.MaxSupportedOutputTokens)
	}
	return nil
}

// Effective only tightens positive limits. Callers further constrain this by
// role, request, context and shared run budgets before provider admission.
func (l ModelOutputLimits) Effective() int {
	if l.MaxOutputTokens > 0 {
		return l.MaxOutputTokens
	}
	return l.MaxSupportedOutputTokens
}
