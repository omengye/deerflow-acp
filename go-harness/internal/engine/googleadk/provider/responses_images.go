package provider

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	openai "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/packages/param"
	"github.com/openai/openai-go/v3/responses"
	"github.com/tidwall/gjson"
	"google.golang.org/genai"
)

type modelImageLimit struct {
	count int
	bytes int64
}

func responsesImageModel(baseURL string) string {
	u, err := url.Parse(baseURL)
	if err != nil || u.Scheme != "https" || !strings.EqualFold(u.Hostname(), "api.openai.com") ||
		(u.Port() != "" && u.Port() != "443") || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		strings.TrimRight(u.EscapedPath(), "/") != "/v1" {
		return ""
	}
	return "gpt-image-2.6-sunburst"
}

func responsesImageToolParam(baseURL string) responses.ToolUnionParam {
	spec := map[string]any{
		"type":          "image_generation",
		"output_format": "png",
	}
	if m := responsesImageModel(baseURL); m != "" {
		spec["model"] = m
	}
	raw, _ := json.Marshal(spec)
	return param.Override[responses.ToolUnionParam](json.RawMessage(raw))
}

func responsesImageFailure(code, message string) *harness.ImageGenerationError {
	kind := "failed"
	detail := strings.ToLower(code + " " + message)
	switch {
	case code == "insufficient_quota" || code == "billing_hard_limit_reached":
		kind = "quota_exceeded"
	case code == "permission_denied" || code == "access_denied" || code == "authentication_error":
		kind = "access_denied"
	case strings.Contains(detail, "complexity") && (strings.Contains(detail, "not supported") || strings.Contains(detail, "unsupported")):
		kind = "unsupported_complexity"
	case strings.Contains(detail, "not supported") || strings.Contains(detail, "unsupported"):
		kind = "unsupported"
	}
	return &harness.ImageGenerationError{Kind: kind, Cause: classifyResponsesError(code, message)}
}

// Only identify explicit image-tool rejections. A text request can carry the
// optional tool too; unrelated model/auth/network failures keep their meaning.
func classifyResponsesImageError(err error) error {
	var api *openai.Error
	if errors.As(err, &api) {
		detail := strings.ToLower(api.Code + " " + api.Message + " " + api.Param)
		if strings.Contains(detail, "image_generation") || strings.Contains(detail, "image generation") || strings.Contains(detail, "image model") {
			classified := responsesImageFailure(api.Code, api.Message)
			classified.Cause = err
			if api.StatusCode == 401 || api.StatusCode == 403 {
				classified.Kind = "access_denied"
			}
			return classified
		}
	}
	return err
}

func decodeResponsesImageCall(item responses.ResponseOutputItemUnion, limit *modelImageLimit) (*genai.Part, error) {
	raw := item.RawJSON()
	status := strings.ToLower(strings.TrimSpace(gjson.Get(raw, "status").String()))
	if status != "" && status != "completed" {
		return nil, responsesImageFailure("image_generation_failed", "image generation status "+status)
	}
	b64 := strings.TrimSpace(gjson.Get(raw, "result").String())
	if b64 == "" {
		return nil, fmt.Errorf("%w: empty Responses image generation result", harness.ErrModelResponseInvalid)
	}
	format := strings.ToLower(strings.TrimSpace(gjson.Get(raw, "output_format").String()))
	mime := "image/png"
	switch format {
	case "", "png":
	case "jpeg", "webp", "gif":
		mime = "image/" + format
	default:
		return nil, fmt.Errorf("%w: unsupported Responses image format", harness.ErrModelResponseInvalid)
	}
	decoded, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid Responses image base64", harness.ErrModelResponseInvalid)
	}
	size := int64(len(decoded))
	if size <= 0 || size > harness.MaxInputImageBytes || limit.count >= harness.MaxInputImagesPerTurn || limit.bytes+size > harness.MaxInputImageTotalBytes {
		return nil, fmt.Errorf("%w: Responses images exceed output limits", harness.ErrModelResponseInvalid)
	}
	limit.count++
	limit.bytes += size
	return &genai.Part{
		InlineData: &genai.Blob{
			MIMEType: mime,
			Data:     decoded,
		},
	}, nil
}
