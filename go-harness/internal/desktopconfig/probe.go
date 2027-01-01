package desktopconfig

import (
	"context"
	"errors"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/configschema"
	adkprovider "github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/provider"
	"github.com/omengye/deerflow-acp/go-harness/internal/launch"
)

func (s service) testModel(request map[string]any) (map[string]any, error) {
	incoming, ok := request["model"].(map[string]any)
	if !ok {
		return nil, errors.New("Missing model configuration")
	}
	data, err := readYAML(s.config)
	if err != nil {
		return nil, err
	}
	network, err := s.probeNetworkConfig(request, data)
	if err != nil {
		return nil, err
	}
	oldProviders, err := configschema.IndexModelProviders(data["model_providers"])
	if err != nil {
		return nil, err
	}
	providers := oldProviders
	if draft, supplied := request["provider"]; supplied {
		row, ok := draft.(map[string]any)
		if !ok || str(row, "id", "") == "" || str(row, "id", "") != str(incoming, "provider_id", "") {
			return nil, errors.New("无效的模型供应商草稿")
		}
		merged, err := mergeModelProvider(row, oldProviders)
		if err != nil {
			return nil, err
		}
		providers = configschema.ModelProviders{str(row, "id", ""): merged}
	}
	models, _, err := validatedModels([]any{incoming}, list(data, "models"), providers, oldProviders)
	if err != nil {
		return nil, err
	}
	model, err := providers.Effective(models[0].(map[string]any))
	if err != nil {
		return nil, err
	}
	provider := nativeProvider(model)
	parameter := harness.OutputTokenParameter(str(model, "output_token_parameter", "auto"))
	values := s.configValues(model)
	apiKey, err := values.Resolve(str(model, "api_key", ""))
	if err != nil {
		return map[string]any{"ok": false, "error_type": "MissingCredential", "note": "请求失败，请检查凭据、地址、模型 ID 和网络；测试最长 30 秒"}, nil
	}
	baseURL, err := values.Resolve(str(model, "base_url", ""))
	if err != nil {
		return map[string]any{"ok": false, "error_type": "InvalidEndpoint", "note": "请求失败，请检查凭据、地址、模型 ID 和网络；测试最长 30 秒"}, nil
	}
	if str(model, "provider_id", "") != "" {
		if err := configschema.ValidateProviderURL(baseURL); err != nil {
			return map[string]any{"ok": false, "error_type": "InvalidEndpoint", "note": "供应商地址无效"}, nil
		}
		baseURL = configschema.ProviderBaseURL(baseURL)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	started := time.Now()
	probeConfig := harness.ModelRoute{ProviderOwnsKey: str(model, "provider_id", "") != "", Provider: provider, API: harness.ModelAPI(str(model, "api", "auto")), Model: str(model, "model", ""), BaseURL: baseURL, APIKey: apiKey, Network: network, OutputTokenParameter: parameter}
	profile, _ := request["profile"].(string)
	if profile != "" && profile != "text" && profile != "agent" {
		return nil, errors.New("invalid model probe profile")
	}
	if profile == "agent" {
		capabilities, err := adkprovider.ProbeAgent(ctx, probeConfig)
		if err != nil {
			return map[string]any{"ok": false, "error_type": "ModelRequestError", "note": "无法构建模型能力测试，请检查配置"}, nil
		}
		return map[string]any{"ok": capabilities.Streaming.OK && capabilities.Tools.OK, "latency_ms": time.Since(started).Milliseconds(), "capabilities": capabilities, "note": "最多两次请求；工具不执行；usage 缺失仍按估算记账；未测试图片和 thinking"}, nil
	}
	err = adkprovider.ProbeText(ctx, probeConfig)
	if err != nil {
		errorType := "ModelRequestError"
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			errorType = "TimeoutError"
		}
		return map[string]any{"ok": false, "error_type": errorType, "note": "请求失败，请检查凭据、地址、模型 ID 和网络；测试最长 30 秒"}, nil
	}
	return map[string]any{"ok": true, "latency_ms": time.Since(started).Milliseconds(), "note": "模型文本请求成功；能力声明仍需按服务商说明设置"}, nil
}

// configValues reads the vault values document refers to as ${secret:NAME},
// from the data directory of the runtime this configuration starts.
func (s service) configValues(document any) launch.ConfigValues {
	return launch.ReadConfigValues(s.config, "", document)
}
