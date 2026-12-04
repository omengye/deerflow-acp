package desktopconfig

import (
	"errors"
	"fmt"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/internal/configschema"
)

func modelProviderDocument(p map[string]any) map[string]any {
	return map[string]any{
		"id": p["id"], "name": p["name"], "provider": p["provider"], "api": str(p, "api", "auto"),
		"base_url": p["base_url"], "catalog": str(p, "catalog", ""),
		"api_key": "", "api_key_configured": str(p, "api_key", "") != "", "clear_api_key": false,
	}
}

// Merge a write-only credential only for the same provider identity, family
// and destination. Discovery, testing and saving all use this path.
func mergeModelProviderDraft(draft map[string]any, existing []any) (map[string]any, error) {
	old, err := configschema.IndexModelProviders(existing)
	if err != nil {
		return nil, err
	}
	return mergeModelProvider(draft, old)
}

func mergeModelProvider(draft map[string]any, existing configschema.ModelProviders) (map[string]any, error) {
	row := cloneMap(draft)
	for key, value := range row {
		switch key {
		case "id", "name", "provider", "api", "base_url", "api_key", "catalog":
			if s, ok := value.(string); ok {
				row[key] = strings.TrimSpace(s)
			}
		case "api_key_configured", "clear_api_key":
			if _, ok := value.(bool); !ok {
				return nil, fmt.Errorf("供应商 %s 必须是布尔值", key)
			}
		default:
			return nil, fmt.Errorf("供应商设置不支持字段 %q", key)
		}
	}
	index, err := configschema.IndexModelProviders([]any{row})
	if err != nil {
		return nil, err
	}
	id := str(row, "id", "")
	row = index[id]
	old := existing[id]
	clearKey := boolValue(row, "clear_api_key", false)
	delete(row, "api_key_configured")
	delete(row, "clear_api_key")
	if old != nil && old["base_url"] == row["base_url"] && old["provider"] == row["provider"] {
		result := cloneMap(old)
		for key, value := range row {
			result[key] = value
		}
		if str(row, "api_key", "") == "" {
			result["api_key"] = old["api_key"]
		}
		row = result
	}
	if clearKey || str(row, "api_key", "") == "" {
		delete(row, "api_key")
	}
	if row["api_key"] == redacted {
		return nil, errors.New("请重新输入供应商密钥")
	}
	return row, nil
}

func mergedModelProviders(document, data map[string]any) ([]any, configschema.ModelProviders, error) {
	existing, err := configschema.IndexModelProviders(data["model_providers"])
	if err != nil {
		return nil, nil, err
	}
	value, present := document["model_providers"]
	if !present {
		return list(data, "model_providers"), existing, nil
	}
	rows, ok := value.([]any)
	if !ok {
		return nil, nil, errors.New("model_providers 必须是数组")
	}
	result := make([]any, 0, len(rows))
	index := configschema.ModelProviders{}
	for _, item := range rows {
		draft, ok := item.(map[string]any)
		if !ok {
			return nil, nil, errors.New("供应商条目必须是对象")
		}
		row, err := mergeModelProvider(draft, existing)
		if err != nil {
			return nil, nil, err
		}
		id := str(row, "id", "")
		if index[id] != nil {
			return nil, nil, fmt.Errorf("供应商标识 %q 重复", id)
		}
		result = append(result, row)
		index[id] = row
	}
	return result, index, nil
}
