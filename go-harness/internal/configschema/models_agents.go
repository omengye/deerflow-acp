package configschema

import (
	"fmt"
	"maps"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func modelAgentFields() []Field {
	fields := []Field{
		{Path: "/default_model", Type: "string", Default: ""},
		{Path: "/models", Type: "model_catalog", Default: []any{}},
		{Path: "/models/*/name", Type: "string", Default: "", MaxLength: 256},
		{Path: "/models/*/display_name", Type: "string", Default: "", MaxLength: 4096},
		{Path: "/models/*/description", Type: "string", Default: "", MaxLength: 4096},
		{Path: "/models/*/provider", Type: "string", Default: "openai", Enum: []string{"openai"}},
		{Path: "/models/*/api", Type: "string", Default: "auto", Enum: []string{"auto", "chat_completions", "responses"}},
		{Path: "/models/*/model", Type: "string", Default: "", MaxLength: 256},
		{Path: "/models/*/api_key", Type: "string", Default: ""},
		{Path: "/models/*/base_url", Type: "string", Default: ""},
		{Path: "/models/*/output_token_parameter", Type: "string", Default: "auto", Enum: []string{"auto", "max_tokens", "max_completion_tokens"}},
		{Path: "/models/*/supports_audio", Type: "boolean", Default: false},
		{Path: "/models/*/supports_vision", Type: "boolean", Default: false},
		{Path: "/models/*/supports_image_generation", Type: "boolean", Default: false},
		{Path: "/models/*/thinking_parameter", Type: "string", Default: "", Enum: []string{"", "unsupported", "enable_thinking", "thinking_type", "reasoning_effort"}},
		{Path: "/models/*/reasoning_efforts", Type: "reasoning_efforts", Nullable: true, Default: nil},
		numeric("models/*", "context_window", "integer", 0, 0, 1<<30),
		numeric("models/*", "max_output_tokens", "integer", 0, 0, 1<<30),
		numeric("models/*", "max_supported_output_tokens", "integer", 0, 0, 1<<30),
		{Path: "/models/*/clear_api_key", Type: "boolean", Default: false},
		{Path: "/subagents/enabled", Type: "boolean", Default: false},
		numeric("subagents", "max_concurrent", "integer", 2, 1, 64),
		{Path: "/subagents/auto_continue", Type: "boolean", Default: false},
		{Path: "/subagents/agents", Type: "agent_map", Default: map[string]any{}},
		{Path: "/subagents/custom_agents", Type: "agent_map", Default: map[string]any{}},
	}
	for _, spec := range []struct {
		key, kind string
		min, max  float64
	}{
		{"timeout_seconds", "number", .001, harness.MaxExecutionTimeoutSeconds},
		{"max_depth", "integer", 1, 3},
		{"background_workers", "integer", 1, 64},
		{"max_tasks_per_root", "integer", 1, 10000},
		{"max_auto_continuations", "integer", 0, 1000},
	} {
		field := numeric("subagents", spec.key, spec.kind, nil, spec.min, spec.max)
		field.ZeroIsDefault = spec.key == "timeout_seconds"
		field.Nullable = true
		fields = append(fields, field)
	}
	fields = append(fields, roleFields()...)
	fields = append(fields, modelCatalogFields()...)
	return fields
}

func modelCatalogFields() []Field {
	return []Field{
		{Path: "/models/*/provider_id", Type: "string", Default: "", MaxLength: 256},
		{Path: "/models/*/catalog_model", Type: "string", Default: "", MaxLength: 256},
		{Path: "/models/*/catalog_provider", Type: "string", Default: "", MaxLength: 256},
		{Path: "/models/*/metadata_sources", Type: "string_map", Default: map[string]any{}},
	}
}

// ProjectModelCatalogMetadata limits the settings document to the public
// catalog match and per-field source strings, including for hand-edited YAML.
func ProjectModelCatalogMetadata(raw, doc map[string]any) error {
	for _, field := range modelCatalogFields() {
		key := strings.TrimPrefix(field.Path, "/models/*/")
		if v, present := raw[key]; present {
			if err := validate(field, v); err != nil {
				return err
			}
			doc[key] = v
		}
	}
	return nil
}

func roleFields() []Field {
	var fields []Field
	for _, collection := range []string{"agents", "custom_agents"} {
		root := "/subagents/" + collection + "/*"
		fields = append(fields,
			Field{Path: root, Type: "agent_role", Default: map[string]any{}},
			Field{Path: root + "/model_settings", Type: "agent_model_settings", Nullable: true, Default: nil},
			Field{Path: root + "/usage", Type: "string", Nullable: true, Default: nil, Enum: []string{"shared", "team_only", "subagent_only"}},
			Field{Path: root + "/description", Type: "string", Nullable: true, Default: nil, MaxBytes: 4096},
			Field{Path: root + "/system_prompt", Type: "string", Nullable: true, Default: nil, MaxBytes: 65536},
			Field{Path: root + "/model", Type: "string", Nullable: true, Default: nil, MaxBytes: 256},
			Field{Path: root + "/reasoning_effort", Type: "string", Nullable: true, Default: nil, Enum: []string{"", "low", "medium", "high", "xhigh", "max"}},
		)
		for _, key := range []string{"tools", "disallowed_tools", "skills", "delegate_to"} {
			kind := "tool_names"
			if key == "skills" || key == "delegate_to" {
				kind = "role_names"
			}
			fields = append(fields, Field{Path: root + "/" + key, Type: kind, Nullable: true, Default: nil})
		}
		for _, spec := range []struct {
			key, kind string
			min, max  float64
		}{
			{"timeout_seconds", "number", .001, harness.MaxExecutionTimeoutSeconds},
			{"model_settings/temperature", "number", 0, 2},
			{"model_settings/max_tokens", "integer", 1, 1 << 30},
		} {
			field := numeric(strings.TrimPrefix(root, "/"), spec.key, spec.kind, nil, spec.min, spec.max)
			field.ZeroIsDefault = spec.key == "timeout_seconds"
			field.Nullable = true
			fields = append(fields, field)
		}
	}
	return fields
}

// CurrentSubagentSettings omits obsolete turn limits from the host YAML
// projection. Other keys stay visible to the normal schema validation.
func CurrentSubagentSettings(settings map[string]any) map[string]any {
	current := maps.Clone(settings)
	delete(current, "max_turns")
	for _, key := range []string{"agents", "custom_agents"} {
		roles, ok := settings[key].(map[string]any)
		if !ok {
			continue
		}
		roles = maps.Clone(roles)
		for name, value := range roles {
			if role, ok := value.(map[string]any); ok {
				role = maps.Clone(role)
				delete(role, "max_turns")
				roles[name] = role
			}
		}
		current[key] = roles
	}
	return current
}

// Role definitions are sparse overlays: omitted/null scalars remain unset and
// nil/empty grants keep their native meanings. Check all present nested keys;
// graph, builtin, model reference and provider checks remain in agents.DecodeConfig.
func validateRoleMaps(document map[string]any) error {
	definitions := map[string]Field{}
	for _, field := range roleFields() {
		definitions[field.Path] = field
	}
	var check func(string, string, any) error
	check = func(schemaPath, actualPath string, value any) error {
		field, ok := definitions[schemaPath]
		if !ok {
			return fmt.Errorf("%s: unsupported role setting", actualPath)
		}
		field.Path = actualPath
		if err := validate(field, value); err != nil {
			return err
		}
		if object, ok := value.(map[string]any); ok {
			for key, child := range object {
				if err := check(schemaPath+"/"+key, actualPath+"/"+key, child); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for _, collection := range []string{"agents", "custom_agents"} {
		roles, _ := document[collection].(map[string]any)
		for name, role := range roles {
			prefix := "/subagents/" + collection + "/"
			if err := check(prefix+"*", prefix+name, role); err != nil {
				return err
			}
		}
	}
	return nil
}

// ValidateModelDraft covers only native model options and credential-edit
// metadata. Opaque provider extensions are retained in the original file, never
// exposed through an unrestricted draft object.
func ValidateModelDraft(model map[string]any) error {
	metadata := map[string]string{"original_name": "string", "api_key_configured": "boolean", "api_key_literal": "boolean"}
	definitions := make(map[string]Field)
	for _, field := range modelAgentFields() {
		if key, ok := strings.CutPrefix(field.Path, "/models/*/"); ok {
			definitions[key] = field
		}
	}
	for key, value := range model {
		if kind, ok := metadata[key]; ok {
			if err := validate(Field{Path: "/models/*/" + key, Type: kind}, value); err != nil {
				return err
			}
			continue
		}
		field, supported := definitions[key]
		if !supported {
			return fmt.Errorf("/models/*/%s: unsupported setting", key)
		}
		if err := validate(field, value); err != nil {
			return err
		}
	}
	// Newer options may be omitted by older clients. Preserve the original
	// required fields and use stored settings for optional fields on save.
	for _, key := range []string{"name", "display_name", "description", "provider", "model", "api_key", "base_url", "supports_vision", "context_window", "clear_api_key"} {
		if _, exists := model[key]; !exists {
			return fmt.Errorf("/models/*/%s: missing setting", key)
		}
	}
	for _, key := range []string{"name", "model"} {
		if value, _ := model[key].(string); strings.TrimSpace(value) == "" || strings.ContainsAny(value, "\r\n") {
			return fmt.Errorf("/models/*/%s: must be a nonempty single-line identifier", key)
		}
	}
	return validateModelReasoning(model)
}

func validateModelReasoning(model map[string]any) error {
	output, err := modelOutputLimits(model)
	if err != nil {
		return err
	}
	if err := output.Validate(); err != nil {
		return err
	}
	provider, _ := model["provider"].(string)
	if provider == "" {
		legacy, _ := model["use"].(string)
		if legacy != "" {
			var err error
			provider, err = harness.NativeModelProvider(legacy)
			if err != nil {
				return err
			}
		}
	}
	parameter, _ := model["output_token_parameter"].(string)
	api, _ := model["api"].(string)
	if err := harness.ValidateModelAPIOptions(provider, harness.ModelAPI(api), harness.OutputTokenParameter(parameter)); err != nil {
		return fmt.Errorf("/models/*/api: %w", err)
	}
	audio, _ := model["supports_audio"].(bool)
	if err := harness.ValidateAudioInput(provider, harness.ModelAPI(api), audio); err != nil {
		return fmt.Errorf("/models/*/supports_audio: %w", err)
	}
	imageGeneration, _ := model["supports_image_generation"].(bool)
	if err := harness.ValidateImageGeneration(provider, harness.ModelAPI(api), imageGeneration); err != nil {
		return fmt.Errorf("/models/*/supports_image_generation: %w", err)
	}
	if _, err := harness.ResolveOutputTokenParameter(provider, "", harness.OutputTokenParameter(parameter)); err != nil {
		return fmt.Errorf("/models/*/output_token_parameter: %w", err)
	}
	var efforts []string
	switch values := model["reasoning_efforts"].(type) {
	case []string:
		efforts = values
	case []any:
		for _, value := range values {
			text, _ := value.(string)
			efforts = append(efforts, text)
		}
	}
	if err := harness.ValidateReasoningEfforts(provider, efforts); err != nil {
		return err
	}
	thinkingParameter, _ := model["thinking_parameter"].(string)
	return (harness.ThinkingConfig{Parameter: thinkingParameter}).Validate(provider, efforts)
}
