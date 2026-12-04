package configschema

import (
	"fmt"
	"maps"
	"net/url"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

// ModelProviders indexes the host-owned connection settings used by linked models.
type ModelProviders map[string]map[string]any

func IndexModelProviders(value any) (ModelProviders, error) {
	providers := ModelProviders{}
	if value == nil {
		return providers, nil
	}
	rows, ok := value.([]any)
	if !ok {
		return nil, fmt.Errorf("model_providers 必须是数组")
	}
	for _, row := range rows {
		p, ok := row.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("供应商条目必须是对象")
		}
		id, _ := p["id"].(string)
		name, _ := p["name"].(string)
		if id == "" || id != strings.TrimSpace(id) || strings.TrimSpace(name) == "" || strings.ContainsAny(id+name, "\r\n") {
			return nil, fmt.Errorf("供应商标识和名称必须是非空单行文本")
		}
		if _, exists := providers[id]; exists {
			return nil, fmt.Errorf("供应商标识 %q 重复", id)
		}
		for _, field := range modelProviderFields() {
			key, item := strings.CutPrefix(field.Path, "/model_providers/*/")
			if v, exists := p[key]; item && exists {
				if err := validate(field, v); err != nil {
					return nil, err
				}
			}
		}
		provider, _ := p["provider"].(string)
		api, _ := p["api"].(string)
		if provider == "" {
			return nil, fmt.Errorf("供应商缺少协议")
		}
		if _, err := harness.ResolveModelAPI(provider, harness.ModelAPI(api)); err != nil {
			return nil, err
		}
		base, _ := p["base_url"].(string)
		if !strings.HasPrefix(base, "$") {
			if err := ValidateProviderURL(base); err != nil {
				return nil, err
			}
		}
		p = maps.Clone(p)
		p["base_url"] = ProviderBaseURL(base)
		if api == "" {
			p["api"] = "auto"
		}
		providers[id] = p
	}
	return providers, nil
}

func ValidateProviderURL(base string) error {
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" || u.ForceQuery {
		return fmt.Errorf("供应商 Base URL 必须是无凭据、查询参数和片段的 HTTP(S) 地址")
	}
	return nil
}

// ProviderBaseURL converts a copied API route into the base expected by the
// selected protocol's SDK. Keep custom tenant and gateway prefixes intact.
func ProviderBaseURL(base string) string {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return base // environment or vault reference, still unresolved
	}
	path := strings.TrimRight(u.EscapedPath(), "/")
	suffixes := []string{"/chat/completions", "/responses"}
	for _, suffix := range suffixes {
		if strings.HasSuffix(path, suffix) {
			path = strings.TrimSuffix(path, suffix)
			break
		}
	}
	u.RawPath = path
	u.Path, _ = url.PathUnescape(path)
	return u.String()
}

// Effective returns a model's connection without altering its stored settings.
func (providers ModelProviders) Effective(model map[string]any) (map[string]any, error) {
	id, exists := model["provider_id"]
	if !exists || id == "" {
		return model, nil
	}
	s, ok := id.(string)
	p := providers[s]
	if !ok || p == nil {
		return nil, fmt.Errorf("模型引用了不存在的供应商 %q", s)
	}
	result := maps.Clone(model)
	delete(result, "use")
	for _, key := range []string{"provider", "api", "base_url", "api_key"} {
		delete(result, key)
		if v, found := p[key]; found {
			result[key] = v
		}
	}
	return result, nil
}

func modelProviderFields() []Field {
	return []Field{
		{Path: "/model_providers", Type: "provider_catalog", Default: []any{}},
		{Path: "/model_providers/*/id", Type: "string", Default: "", MaxLength: 256},
		{Path: "/model_providers/*/name", Type: "string", Default: "", MaxLength: 256},
		{Path: "/model_providers/*/provider", Type: "string", Default: "openai", Enum: []string{"openai"}},
		{Path: "/model_providers/*/api", Type: "string", Default: "auto", Enum: []string{"auto", "chat_completions", "responses"}},
		{Path: "/model_providers/*/base_url", Type: "string", Default: ""},
		{Path: "/model_providers/*/api_key", Type: "string", Default: ""},
		{Path: "/model_providers/*/catalog", Type: "string", Default: "", MaxLength: 256},
		{Path: "/model_providers/*/clear_api_key", Type: "boolean", Default: false},
	}
}
