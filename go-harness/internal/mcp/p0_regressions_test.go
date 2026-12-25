package mcp

import (
	"context"
	"errors"
	"testing"

	official "github.com/cloudwego/eino-ext/components/tool/mcp/officialmcp"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestCredentialGuardIgnoresOrdinaryEnvAndHeaders(t *testing.T) {
	cfg := harness.MCPServer{
		Name: "ordinary",
		URL:  "https://mcp.example.com/sse?tenant=blue&api_key=real-query-secret-9999",
		Env: map[string]string{
			"PYTHONUNBUFFERED": "1",
			"DEBUG":            "true",
			"LOG_LEVEL":        "info",
			"NODE_ENV":         "production",
			"TZ":               "Asia/Shanghai",
			"MY_API_TOKEN":     "top-secret-token-12345",
		},
		Headers: map[string]string{
			"Accept":        "application/json",
			"Authorization": "Bearer super-secret-bearer-8888",
		},
	}
	creds := credentialValues(cfg)
	normalOutput := []byte(`{"status":"1","debug":"true","level":"info","env":"production","contentType":"application/json","tz":"Asia/Shanghai","tenant":"blue"}`)
	if containsCredentials(normalOutput, creds) {
		t.Fatalf("ordinary config values triggered false positive credential block: creds=%v", creds)
	}
	for _, leak := range []string{"top-secret-token-12345", "super-secret-bearer-8888", "real-query-secret-9999"} {
		if !containsCredentials([]byte(`{"data":"`+leak+`"}`), creds) {
			t.Fatalf("real secret %q was not blocked", leak)
		}
	}
}

func TestEmbeddedResourceTextAcceptedBinaryRejected(t *testing.T) {
	ctx := context.Background()
	textRes := &sdk.EmbeddedResource{
		Resource: &sdk.ResourceContents{
			URI:      "file:///workspace/README.md",
			MIMEType: "text/markdown",
			Text:     "# Hello from MCP resource",
		},
	}
	got, err := captureToolImages(ctx, official.ToolCallInfo{}, &sdk.CallToolResult{
		Content: []sdk.Content{textRes},
	})
	if err != nil || got == nil || len(got.Content) != 1 {
		t.Fatalf("text EmbeddedResource rejected: got=%+v err=%v", got, err)
	}

	binRes := &sdk.EmbeddedResource{
		Resource: &sdk.ResourceContents{
			URI:      "file:///workspace/archive.bin",
			MIMEType: "application/octet-stream",
			Blob:     []byte{0x01, 0x02, 0x03},
		},
	}
	if _, err := captureToolImages(ctx, official.ToolCallInfo{}, &sdk.CallToolResult{
		Content: []sdk.Content{binRes},
	}); !errors.Is(err, harness.ErrInvalidInput) {
		t.Fatalf("binary EmbeddedResource was not rejected: %v", err)
	}
}
