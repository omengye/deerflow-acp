package provider

import (
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const maxRetryAfterDelay = 30 * time.Second

func stablePromptEnabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("DEERFLOW_MODEL_STABLE_PROMPT")))
	return v != "0" && v != "false" && v != "off" && v != "no"
}

// canonicalSchema sorts only set-valued `required` arrays in schema positions.
// Defaults, enums, examples and arbitrary extension data remain untouched.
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
		if def := definition(t); def != nil {
			canonicalSchema(def["parameters"])
		}
	}
	slices.SortStableFunc(tools, func(a, b map[string]any) int {
		var left, right string
		if da := definition(a); da != nil {
			left, _ = da["name"].(string)
		}
		if db := definition(b); db != nil {
			right, _ = db["name"].(string)
		}
		return strings.Compare(left, right)
	})
}

type cacheRoute struct {
	endpoint   [sha256.Size]byte
	model, api string
}

func enabledCacheRoute(endpoint, modelName, api string) cacheRoute {
	endpoint = strings.TrimRight(strings.TrimSpace(endpoint), "/")
	if endpoint == "" {
		return cacheRoute{}
	}
	for _, entry := range strings.Split(os.Getenv("DEERFLOW_MODEL_CACHE_CONTROL_ENDPOINTS"), ",") {
		if strings.TrimRight(strings.TrimSpace(entry), "/") == endpoint {
			return cacheRoute{sha256.Sum256([]byte(endpoint)), modelName, api}
		}
	}
	return cacheRoute{}
}

// Model instances can be rebuilt on every turn. Remember only capabilities,
// never prompt material, credentials, or provider error bodies.
var incompatibleCacheRoutes = struct {
	sync.Mutex
	until map[cacheRoute]time.Time
}{until: make(map[cacheRoute]time.Time)}

func (r cacheRoute) rejected() bool {
	if r == (cacheRoute{}) {
		return false
	}
	incompatibleCacheRoutes.Lock()
	defer incompatibleCacheRoutes.Unlock()
	return time.Now().Before(incompatibleCacheRoutes.until[r])
}

func (r cacheRoute) reject() {
	if r == (cacheRoute{}) {
		return
	}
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

func applyPromptCache(raw []byte, route cacheRoute, chat, bypassCache bool) (out []byte, marked bool, err error) {
	out = raw
	if field := gjson.GetBytes(out, "tools"); field.IsArray() {
		var tools []map[string]any
		dec := json.NewDecoder(strings.NewReader(field.Raw))
		dec.UseNumber()
		if err := dec.Decode(&tools); err == nil && len(tools) > 0 {
			canonicalTools(tools, chat)
			if updated, err := sjson.SetBytes(out, "tools", tools); err == nil {
				out = updated
			}
		}
	}
	if !chat || route == (cacheRoute{}) || bypassCache || !stablePromptEnabled() {
		return out, false, nil
	}
	if name := gjson.GetBytes(out, "model").Str; name != "" {
		route.model = name
	}
	if route.rejected() {
		return out, false, nil
	}
	first := gjson.GetBytes(out, "messages.0")
	content := first.Get("content")
	if first.Get("role").Str != "system" || content.Type != gjson.String || content.Str == "" {
		return out, false, nil
	}
	parts := []map[string]any{{"type": "text", "text": content.Str, "cache_control": map[string]string{"type": "ephemeral"}}}
	updated, err := sjson.SetBytes(out, "messages.0.content", parts)
	if err != nil {
		return out, false, err
	}
	return updated, true, nil
}

func rejectsCacheControl(body []byte) bool {
	if !gjson.ValidBytes(body) {
		return false
	}
	obj := gjson.ParseBytes(body)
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

// parseRetryAfter parses Retry-After-Ms (milliseconds) and Retry-After
// (delta seconds or HTTP-date) headers, clamped to [0, maxRetryAfterDelay].
func parseRetryAfter(h http.Header) time.Duration {
	if h == nil {
		return 0
	}
	if ms := strings.TrimSpace(h.Get("Retry-After-Ms")); ms != "" {
		if n, err := strconv.ParseInt(ms, 10, 64); err == nil && n > 0 {
			d := time.Duration(n) * time.Millisecond
			if d > maxRetryAfterDelay {
				return maxRetryAfterDelay
			}
			return d
		}
	}
	ra := strings.TrimSpace(h.Get("Retry-After"))
	if ra == "" {
		return 0
	}
	if secs, err := strconv.ParseFloat(ra, 64); err == nil && secs > 0 {
		d := time.Duration(secs * float64(time.Second))
		if d > maxRetryAfterDelay {
			return maxRetryAfterDelay
		}
		return d
	}
	if t, err := http.ParseTime(ra); err == nil {
		d := time.Until(t)
		if d <= 0 {
			return 0
		}
		if d > maxRetryAfterDelay {
			return maxRetryAfterDelay
		}
		return d
	}
	return 0
}
