package harness

import "testing"

func TestThinkingConfigurationValidation(t *testing.T) {
	for _, tc := range []struct {
		parameter, provider string
		efforts             []string
		valid               bool
	}{
		{"", "openai", nil, true},
		{"unsupported", "openai", []string{"high"}, true},
		{"enable_thinking", "openai", nil, true},
		{"thinking_type", "openai-compatible", nil, true},
		{"reasoning_effort", "openai", []string{"high"}, true},
		{"reasoning_effort", "openai", nil, false},
		{"enable_thinking", "claude", nil, false},
		{"claude", "openai", nil, false},
		{"unknown", "openai", nil, false},
	} {
		if err := (ThinkingConfig{Parameter: tc.parameter}).Validate(tc.provider, tc.efforts); (err == nil) != tc.valid {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}

func TestThinkingSelectionDoesNotInferDefaultEffort(t *testing.T) {
	for _, parameter := range []string{"enable_thinking", "thinking_type", "reasoning_effort", "claude", "", "unsupported"} {
		config := ThinkingConfig{Parameter: parameter}
		for _, mode := range []string{"", "default", "on", "off"} {
			for _, effort := range []string{"", "default", "high"} {
				want := ThinkingModeAllowed(config, mode) && !(parameter == "reasoning_effort" && mode == "on" && effort != "high")
				if err := config.ValidateSelection(mode, effort); (err == nil) != want {
					t.Errorf("%s %s %s: %v", parameter, mode, effort, err)
				}
			}
		}
	}
	if (ThinkingConfig{}).Availability() != "unconfigured" || (ThinkingConfig{Parameter: "unsupported"}).Availability() != "unsupported" {
		t.Fatal("unknown and unsupported capabilities conflated")
	}
}
