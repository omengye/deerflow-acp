package hosttools

import (
	"maps"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/tool/toolutils"
)

// The secret tool's public schema deliberately does not advertise the
// host-sealed value. Validate the public fields with the native function
// tool while its handler claims the full sealed request from the guard.
// Neither the persisted event nor the approved request is mutated here.
type secretFunction struct{ mcpFunction }

func (f secretFunction) ProcessRequest(_ agent.Context, req *model.LLMRequest) error {
	return toolutils.PackTool(req, f)
}

func (f secretFunction) Run(ctx agent.Context, args any) (map[string]any, error) {
	if input, ok := args.(map[string]any); ok {
		if _, sealed := input["value_sealed"]; sealed {
			public := maps.Clone(input)
			delete(public, "value_sealed")
			args = public
		}
	}
	return f.mcpFunction.Run(ctx, args)
}
