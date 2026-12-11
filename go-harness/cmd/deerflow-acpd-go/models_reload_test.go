package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	deerflow "github.com/omengye/deerflow-acp/go-harness"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/launch"
	"github.com/omengye/deerflow-acp/go-harness/internal/localhost"
	"github.com/omengye/deerflow-acp/go-harness/internal/modelstreamtest"
)

func TestHandleModelsReloadRequiresRestartOnlyOnNonModelChanges(t *testing.T) {
	provider := httptest.NewServer(modelstreamtest.RequireStreaming(t, func(w http.ResponseWriter, r *http.Request) {
		_ = modelstreamtest.WriteCompletion(w, map[string]any{
			"id":      "ok-1",
			"object":  "chat.completion",
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "ok"}, "finish_reason": "stop"}},
		})
	}))
	defer provider.Close()

	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	writeYAML := func(defaultModel, maxRuns, extraModel string) {
		t.Helper()
		content := "config_version: eino-harness-v1\n" +
			"default_model: " + defaultModel + "\n" +
			"local_acp:\n" +
			"  max_active_runs: " + maxRuns + "\n" +
			"subagents:\n" +
			"  enabled: false\n" +
			"models:\n" +
			"  - name: model-a\n" +
			"    use: langchain_openai:ChatOpenAI\n" +
			"    model: wire-a\n" +
			"    base_url: " + provider.URL + "/v1\n" +
			"    api_key: key-a\n" +
			extraModel
		if err := os.WriteFile(configPath, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}

	writeYAML("model-a", "2", "")
	startupDefaults := deerflow.Config{DataDir: filepath.Join(dir, "data"), Provider: "openai"}
	cfg := startupDefaults
	maxConn := 16
	explicit := map[string]bool{}
	imported, err := launch.ApplyConfig(configPath, &cfg, &maxConn, explicit)
	if err != nil {
		t.Fatalf("ApplyConfig failed: %v", err)
	}

	ctx := context.Background()
	client, err := deerflow.Open(ctx, cfg)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer client.Close()

	var importedMu sync.RWMutex
	// 1. Model-only edit succeeds via handleModelsReload.
	writeYAML("model-b", "2", "  - name: model-b\n    use: langchain_openai:ChatOpenAI\n    model: wire-b\n    base_url: "+provider.URL+"/v1\n    api_key: key-b\n")
	res, err := handleModelsReload(ctx, localhost.ManagementRequest{
		Operation: "models.reload",
		Fields:    map[string]json.RawMessage{"expected_acp_agents_revision": json.RawMessage(`"acp-v1"`)},
	}, configPath, explicit, startupDefaults, 16, maxConn, "acp-v1", &importedMu, &imported, client)
	if err != nil {
		t.Fatalf("expected live models.reload to succeed, got: %v", err)
	}
	payload := res.(map[string]any)
	if payload["reloaded"] != true || payload["default_model"] != "wire-b" || payload["model_count"] != 2 {
		t.Fatalf("unexpected models.reload result: %+v", payload)
	}

	// 2. Changed acp_agents revision requires restart.
	_, err = handleModelsReload(ctx, localhost.ManagementRequest{
		Operation: "models.reload",
		Fields:    map[string]json.RawMessage{"expected_acp_agents_revision": json.RawMessage(`"acp-v2"`)},
	}, configPath, explicit, startupDefaults, 16, maxConn, "acp-v1", &importedMu, &imported, client)
	var mgmtErr *localhost.ManagementError
	if !errors.As(err, &mgmtErr) || mgmtErr.Code != "restart_required" {
		t.Fatalf("expected restart_required for acp_agents mismatch, got: %v", err)
	}

	// 3. Non-model edit (max_active_runs changed from 2 -> 4) requires restart.
	writeYAML("model-b", "4", "  - name: model-b\n    use: langchain_openai:ChatOpenAI\n    model: wire-b\n    base_url: "+provider.URL+"/v1\n    api_key: key-b\n")
	_, err = handleModelsReload(ctx, localhost.ManagementRequest{
		Operation: "models.reload",
	}, configPath, explicit, startupDefaults, 16, maxConn, "acp-v1", &importedMu, &imported, client)
	if !errors.As(err, &mgmtErr) || mgmtErr.Code != "restart_required" {
		t.Fatalf("expected restart_required for max_active_runs change, got: %v", err)
	}

	// Unused import guard check against harness package.
	_ = harness.ErrInvalidInput
}
