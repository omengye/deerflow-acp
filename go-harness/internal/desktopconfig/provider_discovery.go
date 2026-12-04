package desktopconfig

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/configschema"
	"github.com/omengye/deerflow-acp/go-harness/internal/network"
)

const (
	maxCatalogPages     = 20
	maxCatalogModels    = 2000
	maxCatalogPageBytes = 4 << 20
)

// Listing uses the same draft, saved key and network settings as inference.
// The result is a candidate list. Only a subsequent settings save imports it.
func (s service) listProviderModels(request map[string]any) (map[string]any, error) {
	draft, ok := request["provider"].(map[string]any)
	if !ok {
		return nil, errors.New("请填写供应商信息")
	}
	data, err := readYAML(s.config)
	if err != nil {
		return nil, err
	}
	provider, err := mergeModelProviderDraft(draft, list(data, "model_providers"))
	if err != nil {
		return nil, err
	}
	values := s.configValues(provider)
	key, err := values.Resolve(str(provider, "api_key", ""))
	if err != nil {
		return nil, errors.New("无法读取供应商 API Key，请检查凭据引用")
	}
	base, err := values.Resolve(str(provider, "base_url", ""))
	if err != nil {
		return nil, errors.New("无法读取供应商 Base URL，请检查地址引用")
	}
	kind := str(provider, "provider", "")
	endpoint, err := modelListEndpoint(kind, configschema.ProviderBaseURL(base))
	if err != nil {
		return nil, err
	}
	policy, err := s.probeNetworkConfig(request, data)
	if err != nil {
		return nil, err
	}
	client, err := network.NewClient(policy, "", true)
	if err != nil {
		return nil, errors.New("无法应用网络代理配置")
	}
	defer client.CloseIdleConnections()
	client.CheckRedirect = func(req *http.Request, previous []*http.Request) error {
		if len(previous) >= 5 || req.URL.User != nil || req.URL.Scheme != endpoint.Scheme || !strings.EqualFold(req.URL.Host, endpoint.Host) {
			return http.ErrUseLastResponse
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	return fetchProviderCatalog(ctx, client, endpoint, key)
}

func modelListEndpoint(kind, base string) (*url.URL, error) {
	u, err := url.Parse(base)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, errors.New("请填写以 HTTP 或 HTTPS 开头的 Base URL，并移除内嵌凭据、查询参数和片段")
	}
	if kind != "openai" {
		return nil, errors.New("此协议不支持获取模型")
	}
	return u.JoinPath("models"), nil
}

type providerCatalogPage struct {
	Data    []map[string]any `json:"data"`
	HasMore bool             `json:"has_more"`
	LastID  string           `json:"last_id"`
}

func readCatalogPage(ctx context.Context, client *http.Client, endpoint *url.URL, key string) (providerCatalogPage, error) {
	var page providerCatalogPage
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return page, errors.New("供应商模型列表地址无效")
	}
	req.Header.Set("Accept", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return page, errors.New("获取模型超时，请检查网络或手动添加模型 ID")
		}
		return page, errors.New("无法连接供应商，请检查 Base URL 和网络代理")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return page, fmt.Errorf("获取模型失败（HTTP %d），请检查 Base URL、凭据，或手动添加模型 ID", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxCatalogPageBytes+1))
	if err != nil || len(body) > maxCatalogPageBytes {
		return page, errors.New("无法完整读取模型列表，或列表超出大小限制")
	}
	if err := json.Unmarshal(body, &page); err != nil || page.Data == nil {
		return page, errors.New("供应商未返回有效的模型列表，可手动添加模型 ID")
	}
	return page, nil
}

func fetchProviderCatalog(ctx context.Context, client *http.Client, endpoint *url.URL, key string) (map[string]any, error) {
	models := []map[string]any{}
	seen := map[string]bool{}
	cursors := map[string]bool{}
	truncated := false
	for n := 0; n < maxCatalogPages; n++ {
		page, err := readCatalogPage(ctx, client, endpoint, key)
		if err != nil {
			return nil, err
		}
		for _, raw := range page.Data {
			id := strings.TrimSpace(str(raw, "id", ""))
			if id == "" || len(id) > 256 || strings.IndexFunc(id, unicode.IsControl) >= 0 || seen[id] {
				continue
			}
			if len(models) == maxCatalogModels {
				truncated = true
				break
			}
			models = append(models, discoveredModel(id, raw))
			seen[id] = true
		}
		if !page.HasMore || truncated {
			break
		}
		if len(models) == maxCatalogModels || n+1 == maxCatalogPages {
			truncated = true
			break
		}
		if page.LastID == "" || len(page.LastID) > 1024 || cursors[page.LastID] {
			return nil, errors.New("供应商返回了无效的分页标记，可手动添加模型 ID")
		}
		cursors[page.LastID] = true
		query := endpoint.Query()
		query.Set("after", page.LastID)
		endpoint.RawQuery = query.Encode()
	}
	return map[string]any{"models": models, "truncated": truncated}, nil
}

// Standard OpenAI listings often supply only an ID. Compatible vendors can
// supply explicit limits, including OpenRouter's top_provider output limit.
func discoveredModel(id string, raw map[string]any) map[string]any {
	model := map[string]any{"id": id}
	for _, key := range []string{"display_name", "name"} {
		name := strings.TrimSpace(str(raw, key, ""))
		if name != "" && len(name) <= 4096 && strings.IndexFunc(name, unicode.IsControl) < 0 {
			model["display_name"] = name
			break
		}
	}
	setLimit := func(target string, values ...any) {
		for _, value := range values {
			if n, ok := value.(float64); ok && n > 0 && n <= 1<<30 && n == float64(int(n)) {
				model[target] = int(n)
				return
			}
		}
	}
	top := readObject(raw, "top_provider")
	// Input-only limits do not specify the total context budget. A missing
	// total can still be filled independently from the public catalog.
	setLimit("context_window", raw["context_window"], raw["context_length"], top["context_length"])
	setLimit("max_supported_output_tokens", raw["max_supported_output_tokens"], raw["max_output_tokens"], raw["max_completion_tokens"], top["max_completion_tokens"])
	if efforts := discoveredReasoningEfforts(raw); efforts != nil {
		model["reasoning_efforts"] = efforts
	}
	return model
}

func discoveredReasoningEfforts(raw map[string]any) []string {
	efforts := []string{}
	declared := false
	add := func(field any) {
		values, ok := field.([]any)
		if !ok {
			return
		}
		if len(values) == 0 {
			declared = true
		}
		for _, value := range values {
			effort, ok := value.(string)
			if !ok {
				continue
			}
			declared = true
			if !slices.Contains(efforts, effort) && harness.ValidateReasoningEfforts("openai", []string{effort}) == nil {
				efforts = append(efforts, effort)
			}
		}
	}
	add(raw["reasoning_efforts"])
	for _, option := range list(raw, "reasoning_options") {
		row, _ := option.(map[string]any)
		if str(row, "type", "") == "effort" {
			add(row["values"])
		}
	}
	// An explicit list is authoritative even when no level can be sent.
	if !declared {
		return nil
	}
	return efforts
}
