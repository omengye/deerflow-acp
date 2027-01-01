package guard

import (
	"crypto/sha256"
	"encoding/json"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
	"google.golang.org/adk/v2/model"
)

type secretCallID string
type sealedArguments struct{ before, after [sha256.Size]byte }

func (g *Guard) checkSealedArguments(id string, before, after [sha256.Size]byte) bool {
	value, ok := g.arguments.LoadAndDelete(secretCallID(id))
	return ok && value.(sealedArguments) == (sealedArguments{before, after})
}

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
		var original [sha256.Size]byte
		if !resp.Partial {
			raw, err := json.Marshal(fc.Args)
			if err != nil {
				fc.Args = nil
				return harness.ErrInvalidInput
			}
			original = sha256.Sum256(raw)
			clear(raw)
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
		} else if !found {
			continue
		} else {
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
		if !resp.Partial && g.cfg.Metrics != nil {
			raw, err := json.Marshal(fc.Args)
			if err != nil {
				return harness.ErrInvalidInput
			}
			g.arguments.Store(secretCallID(fc.ID), sealedArguments{original, sha256.Sum256(raw)})
		}
	}
	return nil
}
