package agent_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestACPProviderCircuitOpenMapsStructuredError(t *testing.T) {
	f := newFixture(t, engineFunc(func(context.Context, harness.RunRequest, harness.EventHandler, harness.PermissionHandler) (harness.RunResult, error) {
		return harness.RunResult{}, &harness.ProviderCircuitOpenError{
			Model:      "qwen3.6-plus",
			RetryAfter: 25 * time.Second,
		}
	}))
	c := connect(t, f.service)
	c.initialize(t)
	sid := c.newSession(t, f.cwd)
	id := c.request(t, "session/prompt", promptParams(sid, "hello"))
	for {
		msg := c.read(t)
		if msg.Method != "" {
			continue
		}
		if msg.Error == nil {
			t.Fatalf("expected RPC error for id %d, got result=%s", id, string(msg.Result))
		}
		if msg.Error.Code != -32036 {
			t.Fatalf("expected code -32036, got %+v", msg.Error)
		}
		raw, err := json.Marshal(msg.Error.Data)
		if err != nil {
			t.Fatalf("marshal error data: %v", err)
		}
		var data struct {
			Kind              string `json:"kind"`
			Model             string `json:"model"`
			RetryAfterSeconds int    `json:"retryAfterSeconds"`
			AutomaticReplay   bool   `json:"automaticReplay"`
		}
		if err := json.Unmarshal(raw, &data); err != nil {
			t.Fatalf("unmarshal error data: %v", err)
		}
		if data.Kind != "provider_circuit_open" || data.Model != "qwen3.6-plus" || data.RetryAfterSeconds != 25 || data.AutomaticReplay {
			t.Fatalf("unexpected error data: %+v", data)
		}
		return
	}
}
