package configschema

import (
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestModelProvidersUseOnlyOpenAI(t *testing.T) {
	for _, path := range []string{"/models/*/provider", "/model_providers/*/provider"} {
		if err := ValidateValue(path, "openai"); err != nil {
			t.Fatal(err)
		}
		if err := ValidateValue(path, "claude"); err == nil {
			t.Fatalf("%s accepts Claude", path)
		}
	}
	for _, value := range []string{"ark", "unknown", "claude", "anthropic", "langchain_anthropic:ChatAnthropic"} {
		if err := ValidateValue("/models/*/provider", value); err == nil {
			t.Fatalf("provider remains selectable: %s", value)
		}
		if _, err := harness.NativeModelProvider(value); err == nil {
			t.Fatalf("provider remains routable: %s", value)
		}
		doc := map[string]any{"models": []any{map[string]any{"provider": value, "model": "fixture"}}}
		if err := ValidateNative(doc); err == nil {
			t.Fatalf("provider remains configurable: %s", value)
		}
	}
}
