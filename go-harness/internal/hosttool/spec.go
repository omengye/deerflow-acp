package hosttool

import (
	"encoding/json"
	"fmt"
	"reflect"

	"github.com/google/jsonschema-go/jsonschema"
	reflectschema "github.com/invopop/jsonschema"
)

// Describe reads the existing tool tags (including enum and description=)
// into the JSON Schema accepted by ADK functiontool.New. Inline input types
// keep declarations self-contained across model and MCP request boundaries.
func Describe[T any](name, description string) (*Spec, error) {
	r := reflectschema.Reflector{Anonymous: true, DoNotReference: true}
	source := r.ReflectFromType(reflect.TypeFor[T]())
	source.Version = ""
	raw, err := json.Marshal(source)
	if err != nil {
		return nil, err
	}
	var input jsonschema.Schema
	if err := json.Unmarshal(raw, &input); err != nil {
		return nil, fmt.Errorf("tool %q schema: %w", name, err)
	}
	return &Spec{Name: name, Description: description, InputSchema: &input}, nil
}
