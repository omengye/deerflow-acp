package guard

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

func TestModelSecretSealingPrecedesHistoryAndAuthorization(t *testing.T) {
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	vault, err := secrets.Open(t.Context(), db.DB(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer vault.Close()
	cfg := testConfig()
	cfg.Secrets = vault
	g, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	const token = "fixture-that-must-not-appear-in-history"
	for _, caseName := range []string{"value", "VALUE", "unknown_field", "duplicate", "partial"} {
		t.Run(caseName, func(t *testing.T) {
			args := map[string]any{"name": "TEST", "action": "set", caseName: token}
			response := &model.LLMResponse{Content: genai.NewContentFromFunctionCall("secret_manage", args, genai.RoleModel)}
			fc := response.Content.Parts[0].FunctionCall
			fc.ID = "native"
			if caseName == "duplicate" {
				delete(args, caseName)
				args["value"] = token
				args["VALUE"] = token
			}
			if caseName == "partial" {
				fc.PartialArgs = []*genai.PartialArg{{}}
			}
			_, err := g.afterModel(&toolContext{}, response, nil)
			data, _ := json.Marshal(response)
			if strings.Contains(string(data), token) {
				t.Fatal("secret reached model event")
			}
			if caseName == "partial" {
				if !errors.Is(err, harness.ErrInvalidInput) {
					t.Fatal(err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if caseName == "unknown_field" || caseName == "duplicate" {
				if fc.Args["malformed_arguments"] != true {
					t.Fatal("malformed secret accepted")
				}
				return
			}
			sealed, _ := fc.Args["value_sealed"].(string)
			raw, err := vault.Unseal(secrets.ValueBinding("native", "TEST"), sealed)
			if err != nil || string(raw) != `"`+token+`"` {
				t.Fatal("missing sealed value")
			}
			if _, err = vault.Unseal(secrets.ValueBinding("other", "TEST"), sealed); err == nil {
				t.Fatal("cross-call secret binding")
			}
		})
	}
}
