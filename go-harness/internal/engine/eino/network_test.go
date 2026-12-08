package eino

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/modelstreamtest"
)

func TestModelProbesUseUnifiedProxy(t *testing.T) {
	for _, provider := range []string{"openai", "openai-compatible"} {
		t.Run(provider, func(t *testing.T) {
			var calls atomic.Int32
			proxy := httptest.NewServer(modelstreamtest.RequireStreaming(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.URL.Host != "model.invalid" {
					t.Errorf("unexpected model destination %s", r.URL.Host)
				}
				_ = modelstreamtest.WriteJSON(w, `{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":1,"total_tokens":11}}`)
			}))
			defer proxy.Close()
			policy := harness.NetworkConfig{Proxy: harness.ProxyConfig{Enabled: true, URL: proxy.URL}}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := ProbeModelWithNetwork(ctx, provider, "fixture", "http://model.invalid", "fixture", policy); err != nil {
				t.Fatal(err)
			}
			if calls.Load() != 1 {
				t.Fatalf("model proxy calls=%d", calls.Load())
			}
		})
	}
}

func TestExecutionContractPinsUnifiedProxyWithoutCredentials(t *testing.T) {
	engine := &Engine{}
	original, err := engine.executionContract(nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	engine.config.Network.Proxy.URL = "http://user:secret@proxy.test:8080"
	disabled, err := engine.executionContract(nil, nil, 0)
	if err != nil || original != disabled {
		t.Fatal("disabled retained address changes legacy contract")
	}
	engine.config.Network.Proxy.Enabled = true
	enabled, err := engine.executionContract(nil, nil, 0)
	if err != nil || original == enabled {
		t.Fatal("enabled network policy not pinned")
	}
	engine.config.Network.Proxy.NoProxy = []string{"internal.test"}
	bypass, err := engine.executionContract(nil, nil, 0)
	if err != nil || enabled == bypass {
		t.Fatal("bypass changes not pinned")
	}
}
