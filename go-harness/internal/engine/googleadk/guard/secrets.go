package guard

import (
	"encoding/json"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
	"google.golang.org/adk/v2/model"
)

// ADK appends assistant calls before invoking the tool. Seal on model output so
// neither session events, receipts nor a confirmation contain a raw value.
func (g *Guard) sealSecrets(resp *model.LLMResponse) error {
	if resp.Content == nil {
		return nil
	}
	for _, part := range resp.Content.Parts {
		if part == nil || part.FunctionCall == nil {
			continue
		}
		fc := part.FunctionCall
		if fc.Name != "secret_manage" {
			continue
		}
		// The host model adapter publishes complete function arguments. Fail
		// closed for unresolved partial arguments from other model adapters.
		if len(fc.PartialArgs) > 0 || fc.WillContinue != nil && *fc.WillContinue {
			fc.PartialArgs = nil
			fc.Args = nil
			return harness.ErrInvalidInput
		}
		var value any
		found, invalid := false, false
		for k, v := range fc.Args {
			if strings.EqualFold(k, "value") {
				delete(fc.Args, k)
				if found {
					invalid = true
				}
				found, value = true, v
				continue
			}
			switch k {
			case "action", "name", "kind", "from_path", "delete_source", "generate", "description", "file_name", "version", "dry_run", "fields", "value_sealed", "malformed_arguments":
			default:
				invalid = true
			}
		}
		if invalid {
			fc.Args = map[string]any{"malformed_arguments": true}
			continue
		}
		if !found {
			continue
		}
		if fc.ID == "" || g.cfg.Secrets == nil {
			return harness.ErrPermissionDenied
		}
		raw, err := json.Marshal(value)
		if err != nil {
			return harness.ErrInvalidInput
		}
		name, _ := fc.Args["name"].(string)
		sealed, err := g.cfg.Secrets.Seal(secrets.ValueBinding(fc.ID, name), raw)
		clear(raw)
		if err != nil {
			return err
		}
		fc.Args["value_sealed"] = sealed
	}
	return nil
}
