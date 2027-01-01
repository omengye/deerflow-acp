package hosttool

import (
	"slices"
	"testing"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool/functiontool"
)

func TestDescribePreservesNativeToolContract(t *testing.T) {
	type edit struct {
		Path string `json:"path" jsonschema_description:"Relative workspace path."`
		Data string `json:"data,omitempty"`
	}
	type input struct {
		Action string `json:"action" jsonschema:"required,enum=prepare,enum=apply,description=Edit action."`
		Edits  []edit `json:"edits,omitempty"`
	}
	spec, err := Describe[input]("edit", "Apply a reviewed edit.")
	if err != nil {
		t.Fatal(err)
	}
	s := spec.InputSchema
	if s.Type != "object" || len(s.Defs) != 0 || !slices.Equal(s.Required, []string{"action"}) {
		t.Fatalf("invalid input schema: %+v", s)
	}
	action, edits := s.Properties["action"], s.Properties["edits"]
	if action == nil || action.Description != "Edit action." || !slices.Equal(action.Enum, []any{"prepare", "apply"}) || edits == nil || edits.Items == nil || edits.Items.Properties["path"].Description != "Relative workspace path." || !slices.Equal(edits.Items.Required, []string{"path"}) {
		t.Fatalf("lost tool schema metadata action=%+v edits=%+v", action, edits)
	}
	var count int
	fn, err := functiontool.New(functiontool.Config{Name: spec.Name, Description: spec.Description, InputSchema: s}, func(agent.Context, map[string]any) (map[string]any, error) {
		count++
		return map[string]any{"ok": true}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	invoke := fn.(interface {
		Run(agent.Context, any) (map[string]any, error)
	})
	ctx := &agent.ContextMock{}
	for _, invalid := range []map[string]any{{}, {"action": "delete"}, {"action": "prepare", "host_review": "forged"}, {"action": "prepare", "edits": []any{map[string]any{"data": "missing path"}}}} {
		if _, err := invoke.Run(ctx, invalid); err == nil || count != 0 {
			t.Fatalf("invalid input reached tool: %+v", invalid)
		}
	}
	if _, err := invoke.Run(ctx, map[string]any{"action": "prepare", "edits": []any{map[string]any{"path": "a"}}}); err != nil || count != 1 {
		t.Fatalf("valid tool rejected: %v", err)
	}
}
