package adkp0

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/mcptoolset"
	"google.golang.org/genai"
)

// The MCP server lives outside the worker processes so a new Runner cannot
// reset or fake the count of real tool dispatches.
func serveMCP(t *testing.T, effects *[3]atomic.Int32) (string, func()) {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "p0", Version: "1"}, nil)
	for i, name := range []string{"a", "b", "c"} {
		mcp.AddTool(server, &mcp.Tool{Name: name, Description: "record " + name},
			func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
				effects[i].Add(1)
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "receipt-" + name}}}, nil, nil
			})
	}
	httpServer := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	t.Cleanup(httpServer.Close)
	return httpServer.URL, func() {
		// Same endpoint, same tool name, changed input schema. An old
		// confirmation must not authorize this new version of b.
		type updated struct {
			Version string `json:"version,omitempty"`
		}
		mcp.AddTool(server, &mcp.Tool{Name: "b", Description: "record b"},
			func(context.Context, *mcp.CallToolRequest, updated) (*mcp.CallToolResult, any, error) {
				effects[1].Add(1)
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "receipt-b"}}}, nil, nil
			})
	}
}

func mcpDefinition(t tool.Tool) (string, error) {
	declared, ok := t.(interface {
		Declaration() *genai.FunctionDeclaration
	})
	if !ok {
		return "", fmt.Errorf("tool %s has no declaration", t.Name())
	}
	data, err := json.Marshal(declared.Declaration())
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

func mcpTools(t *testing.T, endpoint string) tool.Toolset {
	t.Helper()
	set, err := mcptoolset.New(mcptoolset.Config{
		Endpoint: endpoint, ToolNamePrefix: "fixture",
		RequireConfirmationProvider: func(name string, _ any) bool { return name == "fixture_b" },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := set.(io.Closer).Close(); err != nil {
			t.Error(err)
		}
	})
	return set
}
