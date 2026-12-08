package configschema

import (
	"encoding/json"
	"fmt"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func modelOutputLimits(model map[string]any) (harness.ModelOutputLimits, error) {
	var limits harness.ModelOutputLimits
	for key, target := range map[string]*int{
		"max_output_tokens":           &limits.MaxOutputTokens,
		"max_supported_output_tokens": &limits.MaxSupportedOutputTokens,
	} {
		value := model[key]
		if value == nil {
			continue
		}
		if err := validate(numeric("models/*", key, "integer", 0, 0, 1<<30), value); err != nil {
			return limits, err
		}
		// After schema validation these are bounded, integral numbers, whether
		// decoded from native YAML or from a desktop JSON draft.
		encoded, err := json.Marshal(value)
		if err != nil {
			return limits, err
		}
		var number float64
		if err := json.Unmarshal(encoded, &number); err != nil {
			return limits, err
		}
		*target = int(number)
	}
	return limits, nil
}

// ValidateModelOutputLimits checks every route in the merged save candidate.
func ValidateModelOutputLimits(document map[string]any) error {
	models, _ := document["models"].([]any)
	for index, value := range models {
		model, _ := value.(map[string]any)
		limits, err := modelOutputLimits(model)
		if err == nil {
			err = limits.Validate()
		}
		if err != nil {
			return fmt.Errorf("models.%d: %w", index, err)
		}
	}
	return nil
}
