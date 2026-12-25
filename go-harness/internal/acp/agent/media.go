package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"unicode"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/acp/protocol"
)

const listArtifactsMethod = "_deerflow/artifacts/list"

type promptRequest struct {
	SessionID   string
	MessageID   string
	PromptID    string
	Traceparent string
	Submission  *wireSubmission
	Prompt      []harness.Content
}

// AssetRef is an internal SDK capability. ACP clients supply supported content
// blocks; arbitrary durable references and unrecognized payloads are rejected.
func decodePrompt(raw json.RawMessage) (promptRequest, error) {
	invalid := func() (promptRequest, error) {
		return promptRequest{}, rpcError(protocol.InvalidParams, "Invalid prompt content")
	}
	if rejectDuplicateKeys(raw) != nil {
		return invalid()
	}
	fields, err := strictObject(raw, "sessionId", "prompt", "messageId", "_meta")
	if err != nil {
		return invalid()
	}
	var req promptRequest
	if json.Unmarshal(fields["sessionId"], &req.SessionID) != nil || !validID(req.SessionID, 256) {
		return invalid()
	}
	// V1 clients such as Paseo also use prefixed IDs. Preserve them verbatim.
	if id, ok := fields["messageId"]; ok {
		if json.Unmarshal(id, &req.MessageID) != nil || !validID(req.MessageID, 256) || strings.IndexFunc(req.MessageID, unicode.IsControl) >= 0 {
			return invalid()
		}
	}
	// Other clients may supply their own metadata alongside DeerFlow extensions.
	var meta struct {
		Traceparent string `json:"traceparent"`
		Deerflow    struct {
			PromptID   json.RawMessage `json:"promptId"`
			Submission json.RawMessage `json:"v2Submission"`
		} `json:"deerflow"`
	}
	if json.Unmarshal(fields["_meta"], &meta) == nil {
		if meta.Traceparent != "" && len(meta.Traceparent) <= 128 && strings.IndexFunc(meta.Traceparent, unicode.IsControl) < 0 {
			req.Traceparent = meta.Traceparent
		}
		if meta.Deerflow.PromptID != nil {
			if json.Unmarshal(meta.Deerflow.PromptID, &req.PromptID) != nil || !validID(req.PromptID, 128) {
				return invalid()
			}
		}
	}
	if meta.Deerflow.Submission != nil {
		if json.Unmarshal(meta.Deerflow.Submission, &req.Submission) != nil || req.Submission == nil || !validID(req.Submission.RequestID, 128) || (req.Submission.Key != nil && !validSubmissionKey(*req.Submission.Key)) {
			return invalid()
		}
	}
	var parts []json.RawMessage
	prompt := bytes.TrimSpace(fields["prompt"])
	if len(prompt) == 0 || prompt[0] != '[' || json.Unmarshal(prompt, &parts) != nil || len(parts) == 0 || len(parts) > 1024 {
		return invalid()
	}
	for _, part := range parts {
		var header struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(part, &header) != nil {
			return invalid()
		}
		allowed := []string{"type", "annotations", "_meta"}
		switch header.Type {
		case "resource":
			block, err := strictObject(part, "type", "resource", "annotations", "_meta")
			if err != nil {
				return invalid()
			}
			resource, err := strictObject(block["resource"], "uri", "mimeType", "text", "blob", "_meta")
			if err != nil {
				return invalid()
			}
			var uri, text, blob, mime string
			_, hasText := resource["text"]
			_, hasBlob := resource["blob"]
			if hasText == hasBlob || json.Unmarshal(resource["uri"], &uri) != nil || (resource["mimeType"] != nil && json.Unmarshal(resource["mimeType"], &mime) != nil) {
				return invalid()
			}
			if hasText && (bytes.Equal(resource["text"], []byte("null")) || json.Unmarshal(resource["text"], &text) != nil) {
				return invalid()
			}
			if hasBlob && (json.Unmarshal(resource["blob"], &blob) != nil || blob == "") {
				return invalid()
			}
			u, err := url.Parse(uri)
			if req.Submission != nil && err == nil && u.Scheme != "" && u.Scheme != "attachment" && u.User == nil && len(uri) <= 8192 {
				if hasText {
					req.Prompt = append(req.Prompt, harness.Content{Type: "resource", URI: uri, Text: text, MimeType: mime})
				} else {
					req.Prompt = append(req.Prompt, harness.Content{Type: "resource_blob", URI: uri, Data: blob, MimeType: mime})
				}
				continue
			}
			if err != nil || u.Scheme != "attachment" || u.Host != "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || !strings.HasPrefix(u.Path, "/") || len(uri) > 2048 {
				return invalid()
			}
			if hasText && mime != "text/plain" {
				return invalid()
			}
			req.Prompt = append(req.Prompt, harness.Content{Type: "attachment", Name: strings.TrimPrefix(u.Path, "/"), Text: text, Data: blob, MimeType: mime})
			continue
		case "text":
			allowed = append(allowed, "text")
		case "audio":
			allowed = append(allowed, "data", "mimeType")
		case "image":
			allowed = append(allowed, "data", "mimeType", "uri", "name")
		case "resource_link":
			allowed = append(allowed, "uri", "name", "mimeType", "size", "description", "title", "icons")
		default:
			return invalid()
		}
		block, err := strictObject(part, allowed...)
		if err != nil {
			return invalid()
		}
		var c harness.Content
		if json.Unmarshal(part, &c) != nil {
			return invalid()
		}
		switch c.Type {
		case "text":
			if _, ok := block["text"]; !ok {
				return invalid()
			}
		case "image", "audio":
			if c.Data == "" || c.MimeType == "" || c.URI != "" {
				return invalid()
			}
		case "resource_link":
			if c.URI == "" || c.Name == "" {
				return invalid()
			}
			if req.Submission != nil {
				u, err := url.Parse(c.URI)
				if err != nil || u.Scheme == "" || u.User != nil || u.Scheme == "deerflow-asset" || len(c.URI) > 8192 || (c.Size != nil && *c.Size < 0) {
					return invalid()
				}
				// An ACP link describes a resource even if this host cannot open it.
				c.Type = "resource_reference"
			}
		}
		req.Prompt = append(req.Prompt, c)
	}
	return req, nil
}

// Only ACP fields are emitted. Internal asset metadata never enters wire
// history, and each image is hydrated separately to remain below frame limits.
func (a *Agent) wireContent(ctx context.Context, sessionID string, c harness.Content) (map[string]any, error) {
	c, err := a.service.ProjectContent(ctx, sessionID, c)
	if err != nil {
		return nil, err
	}
	switch c.Type {
	case "text":
		return map[string]any{"type": "text", "text": c.Text}, nil
	case "image", "audio":
		return map[string]any{"type": c.Type, "data": c.Data, "mimeType": c.MimeType}, nil
	case "resource", "resource_blob":
		resource := map[string]string{"uri": c.URI}
		if c.Type == "resource_blob" {
			resource["blob"] = c.Data
		} else {
			resource["text"] = c.Text
		}
		if c.MimeType != "" {
			resource["mimeType"] = c.MimeType
		}
		return map[string]any{"type": "resource", "resource": resource}, nil
	case "resource_link", "resource_reference":
		m := map[string]any{"type": "resource_link", "uri": c.URI, "name": c.Name}
		if c.OutputURI != "" {
			m["_meta"] = map[string]any{"deerflow": map[string]any{"outputUri": c.OutputURI}}
		}
		if c.MimeType != "" {
			m["mimeType"] = c.MimeType
		}
		if c.Size != nil {
			m["size"] = *c.Size
		}
		if c.Description != "" {
			m["description"] = c.Description
		}
		return m, nil
	default:
		return nil, harness.ErrInvalidInput
	}
}

func (a *Agent) artifactRequest(ctx context.Context, raw json.RawMessage) (any, error) {
	invalid := func() (any, error) { return nil, rpcError(protocol.InvalidParams, "Invalid artifact parameters") }
	if len(raw) > 4096 || rejectDuplicateKeys(raw) != nil {
		return invalid()
	}
	fields, err := strictObject(raw, "sessionId")
	if err != nil {
		return invalid()
	}
	var sessionID string
	if json.Unmarshal(fields["sessionId"], &sessionID) != nil || !validID(sessionID, 256) {
		return invalid()
	}
	// Keep the ownership lease for both listing and projection.
	ctx, release, err := a.service.Coordinator.Begin(ctx, sessionID, a.owner)
	if err != nil {
		return nil, err
	}
	defer release()
	items := make([]any, 0)
	if a.service.Assets == nil {
		return map[string]any{"artifacts": items}, nil
	}
	contents, err := a.service.Assets.ListArtifacts(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	for _, c := range contents {
		item, err := a.wireContent(ctx, sessionID, c)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return map[string]any{"artifacts": items}, nil
}
