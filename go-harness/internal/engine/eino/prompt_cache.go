package eino

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Keep the complete instruction in the ADK. Only the outbound wire adapter
// is allowed to mark a prefix, and only after checking the actual system text.
func agentInstruction(ctx context.Context, base, dynamic string, media *mediaProjection) (instruction, prefix string) {
	stopped, image := stoppedToolInstruction(ctx), media.imageGenerationInstruction()
	if !stablePromptEnabled() {
		return base + dynamic + toolFailureInstruction + stopped + image, ""
	}
	prefix = base + toolFailureInstruction + image
	return prefix + dynamic + stopped, prefix
}

func stablePromptEnabled() bool { return !envDisabled("DEERFLOW_MODEL_STABLE_PROMPT") }

// Only sort set-valued required lists in schema positions. Defaults, enums,
// examples and arbitrary extension data (including keys named required) are data.
func canonicalSchema(node any) {
	obj, ok := node.(map[string]any)
	if !ok {
		return
	}
	if list, ok := obj["required"].([]any); ok {
		names := make([]string, len(list))
		for i, v := range list {
			name, valid := v.(string)
			if !valid {
				return
			}
			names[i] = name
		}
		slices.Sort(names)
		obj["required"] = names
	}
	for key, child := range obj {
		switch key {
		case "properties", "patternProperties", "definitions", "$defs", "dependentSchemas":
			nodes, _ := child.(map[string]any)
			for _, sub := range nodes {
				canonicalSchema(sub)
			}
		case "allOf", "anyOf", "oneOf", "prefixItems", "items":
			if nodes, ok := child.([]any); ok {
				for _, sub := range nodes {
					canonicalSchema(sub)
				}
			} else {
				canonicalSchema(child)
			}
		case "additionalProperties", "not", "if", "then", "else", "contains", "propertyNames", "unevaluatedProperties":
			canonicalSchema(child)
		}
	}
}

func canonicalTools(tools []map[string]any, chat bool) {
	definition := func(tool map[string]any) map[string]any {
		if !chat {
			return tool
		}
		fn, _ := tool["function"].(map[string]any)
		return fn
	}
	for _, t := range tools {
		canonicalSchema(definition(t)["parameters"])
	}
	slices.SortStableFunc(tools, func(a, b map[string]any) int {
		left, _ := definition(a)["name"].(string)
		right, _ := definition(b)["name"].(string)
		return strings.Compare(left, right)
	})
}

type cacheRoute struct {
	endpoint   [sha256.Size]byte
	model, api string
}

func enabledCacheRoute(endpoint, model, api string) cacheRoute {
	endpoint = strings.TrimRight(strings.TrimSpace(endpoint), "/")
	if endpoint == "" {
		return cacheRoute{}
	}
	for _, entry := range strings.Split(os.Getenv("DEERFLOW_MODEL_CACHE_CONTROL_ENDPOINTS"), ",") {
		if strings.TrimRight(strings.TrimSpace(entry), "/") == endpoint {
			return cacheRoute{sha256.Sum256([]byte(endpoint)), model, api}
		}
	}
	return cacheRoute{}
}

var errCacheControlRejected = errors.New("provider rejected cache_control")

// Model instances can be rebuilt on every turn. Remember only capabilities,
// never prompt material, credentials, or provider error bodies.
var incompatibleCacheRoutes = struct {
	sync.Mutex
	until map[cacheRoute]time.Time
}{until: make(map[cacheRoute]time.Time)}

func (r cacheRoute) rejected() bool {
	incompatibleCacheRoutes.Lock()
	defer incompatibleCacheRoutes.Unlock()
	return time.Now().Before(incompatibleCacheRoutes.until[r])
}

func (r cacheRoute) reject() {
	incompatibleCacheRoutes.Lock()
	defer incompatibleCacheRoutes.Unlock()
	entries := incompatibleCacheRoutes.until
	if len(entries) >= 256 {
		var oldest cacheRoute
		for key, until := range entries {
			if oldest == (cacheRoute{}) || until.Before(entries[oldest]) {
				oldest = key
			}
		}
		delete(entries, oldest)
	}
	entries[r] = time.Now().Add(time.Hour)
}

// Only transform the two owned fields. In particular never re-encode image
// data, tool arguments or provider-specific turn history through interface{}.
func (a *modelAttempt) chatPayload(_ context.Context, _ []*schema.Message, raw []byte) ([]byte, error) {
	if field := gjson.GetBytes(raw, "tools"); field.IsArray() {
		var tools []map[string]any
		dec := json.NewDecoder(strings.NewReader(field.Raw))
		dec.UseNumber()
		if err := dec.Decode(&tools); err != nil {
			return nil, err
		}
		canonicalTools(tools, true)
		var err error
		raw, err = sjson.SetBytes(raw, "tools", tools)
		if err != nil {
			return nil, err
		}
	}
	if a.route == (cacheRoute{}) || a.prefix == "" || a.bypassCache {
		return raw, nil
	}
	if name := gjson.GetBytes(raw, "model").Str; name != "" {
		a.route.model = name
	}
	if a.route.rejected() {
		return raw, nil
	}
	first := gjson.GetBytes(raw, "messages.0")
	content := first.Get("content")
	if first.Get("role").Str != "system" || content.Type != gjson.String || !strings.HasPrefix(content.Str, a.prefix) {
		return raw, nil
	}
	parts := []map[string]any{{"type": "text", "text": a.prefix, "cache_control": map[string]string{"type": "ephemeral"}}}
	if suffix := strings.TrimPrefix(content.Str, a.prefix); suffix != "" {
		parts = append(parts, map[string]any{"type": "text", "text": suffix})
	}
	marked, err := sjson.SetBytes(raw, "messages.0.content", parts)
	a.marked = err == nil
	return marked, err
}

func rejectsCacheControl(body []byte) bool {
	if !gjson.ValidBytes(body) {
		return false
	}
	obj := gjson.ParseBytes(body)
	// Reject mixed payloads conservatively. A provider can attach a warning
	// to a real delta or usage before reporting a terminal error.
	if obj.Get("choices.0").Exists() || obj.Get("usage").IsObject() || obj.Get("delta").Exists() || obj.Get("output").Exists() {
		return false
	}
	if detail := obj.Get("error"); detail.IsObject() {
		obj = detail
	}
	param := strings.ToLower(obj.Get("param").Str)
	message := strings.ToLower(obj.Get("message").Str)
	code := strings.ToLower(obj.Get("code").Str)
	if param != "" && !cacheFieldMentioned(param) || param == "" && !cacheFieldMentioned(message) {
		return false
	}
	switch code {
	case "unsupported_parameter", "unknown_parameter", "invalid_parameter", "extra_forbidden":
		return true
	}
	for _, term := range []string{"unsupported", "not supported", "does not support", "unknown", "unrecognized", "unexpected", "not allowed", "not permitted", "extra inputs", "invalid field", "invalid parameter", "forbidden field"} {
		if strings.Contains(message, term) {
			return true
		}
	}
	return false
}

func cacheFieldMentioned(message string) bool {
	return slices.Contains(strings.FieldsFunc(message, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_')
	}), "cache_control")
}
