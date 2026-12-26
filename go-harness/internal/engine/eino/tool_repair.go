package eino

import (
	"encoding/json"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/cloudwego/eino/schema"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/omengye/deerflow-acp/go-harness/internal/toolargs"
)

// Reject duplicate keys even inside arrays of edits. JSON decoding directly
// into a map would silently select the last spelling.
func uniqueJSON(raw string) bool {
	if !utf8.ValidString(raw) {
		return false
	}
	d := json.NewDecoder(strings.NewReader(raw))
	d.UseNumber()
	var walk func(int) bool
	walk = func(depth int) bool {
		if depth > 64 {
			return false
		}
		tok, err := d.Token()
		if err != nil {
			return false
		}
		switch tok {
		case json.Delim('{'):
			keys := map[string]bool{}
			for d.More() {
				k, err := d.Token()
				key, ok := k.(string)
				if err != nil || !ok || keys[key] || !walk(depth+1) {
					return false
				}
				keys[key] = true
			}
			_, err = d.Token()
		case json.Delim('['):
			for d.More() {
				if !walk(depth + 1) {
					return false
				}
			}
			_, err = d.Token()
		}
		return err == nil
	}
	if !walk(0) {
		return false
	}
	_, err := d.Token()
	return err == io.EOF
}

// Limit conversion to pagination controls on read operations. No command,
// credential, permission, content, path or optimistic version is synthesized.
func repairArguments(call schema.ToolCall, tools []*schema.ToolInfo) (string, bool) {
	raw := call.Function.Arguments
	if envDisabled("DEERFLOW_MODEL_TOOL_REPAIR") || len(raw) > 64<<10 || call.ID == "" || call.Type != "" && call.Type != "function" {
		return raw, false
	}
	switch call.Function.Name {
	case "read_file", "read_tool_output", "list_directory", "search_files", "search_memory", "ls", "grep", "glob", "read_workspace":
	default:
		return raw, false
	}
	value := strings.TrimSpace(raw)
	if strings.HasPrefix(value, "```json\n") && strings.HasSuffix(value, "\n```") {
		value = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(value, "```json\n"), "\n```"))
	} else if strings.HasPrefix(value, "\"") {
		if json.Unmarshal([]byte(value), &value) != nil {
			return raw, false
		}
	} else if !strings.Contains(value, "\"offset\"") && !strings.Contains(value, "\"limit\"") && !strings.Contains(value, "\"max_bytes\"") && !strings.Contains(value, "\"start_line\"") && !strings.Contains(value, "\"end_line\"") {
		return raw, false
	}
	fields, ok := toolargs.Object([]byte(value))
	if !ok || !uniqueJSON(value) {
		return raw, false
	}
	var bound *schema.ToolInfo
	for _, t := range tools {
		if t != nil && t.Name == call.Function.Name {
			if bound != nil {
				return raw, false
			}
			bound = t
		}
	}
	if bound == nil || bound.ParamsOneOf == nil {
		return raw, false
	}
	definition, err := bound.ToJSONSchema()
	if err != nil || definition == nil {
		return raw, false
	}
	data, err := json.Marshal(definition)
	if err != nil {
		return raw, false
	}
	var spec jsonschema.Schema
	if json.Unmarshal(data, &spec) != nil || spec.Type != "object" {
		return raw, false
	}
	changed := false
	for key, field := range fields {
		property := spec.Properties[key]
		if property == nil || string(field) == "null" {
			return raw, false
		}
		switch key {
		case "limit", "offset", "max_bytes", "start_line", "end_line":
			if property.Type != "integer" || len(field) < 2 || field[0] != '"' {
				continue
			}
			var s string
			if json.Unmarshal(field, &s) != nil {
				return raw, false
			}
			n, err := strconv.ParseUint(s, 10, 31)
			if err != nil || strconv.FormatUint(n, 10) != s {
				return raw, false
			}
			fields[key] = json.RawMessage(s)
			changed = true
		}
	}
	if changed {
		encoded, err := json.Marshal(fields)
		if err != nil {
			return raw, false
		}
		value = string(encoded)
	}
	if value == strings.TrimSpace(raw) {
		return raw, false
	}
	var instance any
	resolved, err := spec.Resolve(nil)
	if err != nil || json.Unmarshal([]byte(value), &instance) != nil || resolved.Validate(instance) != nil {
		return raw, false
	}
	return value, true
}
func repairedGroup(msg *schema.Message, tools []*schema.ToolInfo) *schema.Message {
	if msg == nil || len(msg.ToolCalls) == 0 || outputExhausted(msg) {
		return msg
	}
	ids := map[string]bool{}
	var out *schema.Message
	for i, call := range msg.ToolCalls {
		if call.ID == "" || ids[call.ID] {
			return msg
		}
		ids[call.ID] = true
		if raw, ok := repairArguments(call, tools); ok {
			if out == nil {
				out = dropPrivate(msg)
				out.ToolCalls = append([]schema.ToolCall(nil), msg.ToolCalls...)
			}
			out.ToolCalls[i].Function.Arguments = raw
		}
	}
	if out != nil {
		return out
	}
	return msg
}
