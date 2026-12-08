package eino

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/agents"
	"github.com/omengye/deerflow-acp/go-harness/internal/modelstreamtest"
)

func TestRoleProviderOptionsReachWireWithinBudget(t *testing.T) {
	for _, effort := range []string{"high", "xhigh"} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", effort, stream), func(t *testing.T) {
				var calls atomic.Int32
				server := httptest.NewServer(modelstreamtest.RequireStreaming(t, func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					var body map[string]any
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
						http.Error(w, "fixture", 400)
						return
					}
					if body["reasoning_effort"] != effort {
						t.Errorf("reasoning_effort=%v", body["reasoning_effort"])
					}
					cap, absent := "max_completion_tokens", "max_tokens"
					if body[cap] != float64(1536) || body[absent] != nil {
						t.Errorf("token limits: %s=%v %s=%v", cap, body[cap], absent, body[absent])
					}
					if body["model"] != "fixture-model" {
						t.Error("lost selected model")
					}
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, "data: {\"id\":\"fixture\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"done\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":1,\"total_tokens\":11}}\n\ndata: [DONE]\n\n")
				}))
				defer server.Close()
				ctx := context.Background()
				cfg := Config{Provider: "openai", Model: "fixture-model", APIKey: "fixture", BaseURL: server.URL, Budget: harness.BudgetLimits{MaxTokens: 20000}}
				chat, err := newModel(ctx, cfg, cfg.Model)
				if err != nil {
					t.Fatal(err)
				}
				spec := agents.Spec{Model: cfg.Model, ReasoningEffort: effort, ModelSettings: harness.AgentModelSettings{MaxTokens: rolePointer(4000)}}
				tuning, err := (&Engine{config: cfg}).roleTuning(spec)
				if err != nil {
					t.Fatal(err)
				}
				budget := &runBudget{limits: cfg.Budget}
				lifecycle := newRunIO(ctx)
				tracked := &trackedModel{inner: chat, io: lifecycle, budget: budget, sink: &eventSink{}, settings: spec.ModelSettings, tuning: tuning, outputLimits: harness.ModelOutputLimits{MaxSupportedOutputTokens: 1536}}
				input := []*schema.Message{schema.UserMessage("fixture")}
				var answer string
				if stream {
					reader, err := tracked.Stream(ctx, input, model.WithTemperature(1))
					if err != nil {
						t.Fatal(err)
					}
					defer reader.Close()
					for {
						chunk, err := reader.Recv()
						if errors.Is(err, io.EOF) {
							break
						}
						if err != nil {
							t.Fatal(err)
						}
						answer += chunk.Content
					}
				} else {
					result, err := tracked.Generate(ctx, input, model.WithTemperature(1))
					if err != nil {
						t.Fatal(err)
					}
					answer = result.Content
				}
				lifecycle.closeAndWait()
				if answer != "done" || calls.Load() != 1 || budget.held != 0 || budget.spent != 11 {
					t.Fatalf("answer=%q calls=%d budget=%+v", answer, calls.Load(), budget)
				}
			})
		}
	}
}

func TestConfiguredRoleProviderValidationAtStartup(t *testing.T) {
	for _, tc := range []struct {
		provider string
		role     harness.AgentConfig
		want     string
	}{
		{"openai", harness.AgentConfig{ReasoningEffort: "unknown"}, "reasoning_effort"},
	} {
		t.Run(tc.provider+"/"+tc.want, func(t *testing.T) {
			tc.role.Model = "child"
			_, err := New(context.Background(), Config{Model: "root", ChatModel: &scriptedModel{}, ModelRoutes: map[string]harness.ModelRoute{"child": {Provider: tc.provider, Model: "unused"}}, Subagents: &harness.SubagentsConfig{Agents: map[string]harness.AgentConfig{"general-purpose": tc.role}}})
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "subagents.agents.general-purpose") {
				t.Fatalf("err=%v", err)
			}
		})
	}
}
