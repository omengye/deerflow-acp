package eino

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestSessionReasoningModelWire(t *testing.T) {
	for _, provider := range []string{"openai", "openai-compatible"} {
		t.Run(provider, func(t *testing.T) {
			wantEfforts := []string{"high", "xhigh", "max", ""}
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				call := calls.Add(1)
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				if int(call) > len(wantEfforts) {
					t.Error("unadvertised effort reached the provider")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				want := wantEfforts[call-1]
				if (want == "" && body["reasoning_effort"] != nil) || (want != "" && body["reasoning_effort"] != want) {
					t.Errorf("call %d effort=%v, want %q", call, body["reasoning_effort"], want)
				}
				if r.URL.Path != "/v1/chat/completions" || body["model"] != "remote-model" {
					t.Errorf("unexpected model route: %s model=%v", r.URL.Path, body["model"])
				}
				if body["max_completion_tokens"] != float64(256) || body["max_tokens"] != nil {
					t.Errorf("model output limit: completion=%v legacy=%v", body["max_completion_tokens"], body["max_tokens"])
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"id\":\"fixture\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"done\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":1,\"total_tokens\":11}}\n\ndata: [DONE]\n\n")
			}))
			defer server.Close()
			e := newTestEngine(t, Config{
				Provider: provider, Model: "fixture", APIKey: "fixture", BaseURL: server.URL + "/v1",
				ModelRoutes:           map[string]harness.ModelRoute{"configured": {Provider: provider, Model: "remote-model", BaseURL: server.URL + "/v1", APIKey: "fixture"}},
				ModelReasoningEfforts: map[string][]string{"configured": {"high", "xhigh", "max"}, "fixture": {"low", "high"}},
				ModelOutputLimits:     map[string]harness.ModelOutputLimits{"configured": {MaxSupportedOutputTokens: 256}},
			})
			for i, effort := range wantEfforts {
				req := request(fmt.Sprintf("effort-%d", i))
				req.Session.ID = fmt.Sprintf("session-%d", i)
				req.Session.Model, req.Session.ReasoningEffort = "configured", effort
				result, err := e.Run(context.Background(), req, nil, nil)
				if err != nil || result.StopReason != "end_turn" {
					t.Fatalf("result=%+v error=%v", result, err)
				}
			}
			for _, effort := range []string{"xhigh", "max"} {
				req := request("unsupported-" + effort)
				req.Session.Model, req.Session.ReasoningEffort = "fixture", effort
				if _, err := e.Run(context.Background(), req, nil, nil); err == nil {
					t.Fatalf("unadvertised effort %q was accepted", effort)
				}
			}
			if int(calls.Load()) != len(wantEfforts) {
				t.Fatalf("provider calls=%d", calls.Load())
			}
		})
	}
}

func TestSessionReasoningResumeIdentity(t *testing.T) {
	req := request("identity")
	original := itemFor(req)
	req.Session.ReasoningEffort = "high"
	if original == itemFor(req) {
		t.Fatal("an interrupted turn must not accept a different effort")
	}
	raw, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	var legacy map[string]any
	if err := json.Unmarshal(raw, &legacy); err != nil {
		t.Fatal(err)
	}
	if _, ok := legacy["ReasoningEffort"]; ok {
		t.Fatal("default effort changed legacy checkpoint encoding")
	}
}
