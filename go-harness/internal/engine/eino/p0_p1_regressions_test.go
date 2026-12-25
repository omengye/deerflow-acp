package eino

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/cloudwego/eino/adk"
	einosession "github.com/cloudwego/eino/adk/session"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestOverflowCompactionRespectsContextWindow(t *testing.T) {
	store := einosession.NewInMemoryStore[*schema.Message](nil)
	const window = 6000
	summaries := 0
	model := &scriptedModel{stream: func(_ context.Context, _ int, messages []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
		tokens, err := estimateModelTokens(messages, nil)
		if err != nil {
			return nil, err
		}
		if tokens >= window {
			return nil, fmt.Errorf("%w: model received %d tokens exceeding window %d", harness.ErrContextLimit, tokens, window)
		}
		if len(messages) > 0 && (strings.Contains(messages[0].Content, "tasked with summarizing conversations") || strings.Contains(messages[0].Content, "负责总结对话")) {
			summaries++
			return textStream("Compact factual handoff of prior work."), nil
		}
		return textStream("done"), nil
	}}
	engine := newTestEngine(t, Config{
		ChatModel:      model,
		Model:          "test-model",
		SessionStore:   store,
		ContextWindows: map[string]int{"test-model": window},
		Budget:         harness.DefaultBudgetLimits(),
		Compaction:     harness.CompactionConfig{Enabled: true, ContextMessages: 1000, ContextTokens: 1_000_000, KeepRecentMessages: 1},
	})
	// Build up turns that jump past the 6000-token context window.
	for i := 0; i < 4; i++ {
		req := request(string(rune('a' + i)))
		req.Session.Model = "test-model"
		req.Input[0].Text = strings.Repeat("detailed project note about subsystem behavior ", 140)
		res, err := engine.Run(context.Background(), req, nil, nil)
		if err != nil || res.StopReason != "end_turn" {
			t.Fatalf("turn %d failed: res=%+v err=%v", i, res, err)
		}
	}
	if summaries == 0 {
		t.Fatal("expected at least one compaction summary within context window")
	}
}

func TestCompactionStillCompactsOldHistoryWithLargeRecentMessage(t *testing.T) {
	original := []*schema.Message{
		schema.SystemMessage("policy"),
		schema.UserMessage("old turn 1"),
		schema.AssistantMessage(strings.Repeat("old analysis ", 500), nil),
		schema.UserMessage("old turn 2"),
		schema.AssistantMessage(strings.Repeat("more old analysis ", 500), nil),
		schema.UserMessage("write big file"),
		{Role: schema.Assistant, ToolCalls: []schema.ToolCall{{ID: "w1", Type: "function", Function: schema.FunctionCall{Name: "write_file", Arguments: `{"path":"a.txt"}`}}}},
		{Role: schema.Tool, ToolName: "write_file", ToolCallID: "w1", Content: strings.Repeat("write effect evidence ", 4000)},
	}
	compacted, err := finalizeCompactionWithOptions(original, schema.AssistantMessage("Prior analysis summarized.", nil), 2, maxRetainedBytes, true)
	if err != nil {
		t.Fatalf("expected old history compaction to succeed: %v", err)
	}
	if len(compacted) >= len(original) {
		t.Fatalf("history did not shrink: before=%d after=%d", len(original), len(compacted))
	}
	last := compacted[len(compacted)-1]
	if last.ToolCallID != "w1" || !strings.Contains(last.Content, "write effect evidence") {
		t.Fatal("final write_file effect evidence was not preserved")
	}
}

func TestToolMiddlewareConcurrentBeforeAgentRace(t *testing.T) {
	mw := &toolMiddleware{
		permissionMode: harness.PermissionMode("auto"),
		protected:      map[string]bool{},
		trusted:        map[string]bool{"task": true, "skill": true, "write_todos": true},
	}
	tools := []tool.BaseTool{&recordingTool{}}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 40; j++ {
				_, _, err := mw.BeforeAgent(context.Background(), &adk.ChatModelAgentContext{Tools: tools})
				if err != nil {
					t.Errorf("BeforeAgent: %v", err)
				}
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 40; j++ {
				_ = mw.isTrusted("read_workspace")
				_ = mw.requiresPermission("read_workspace")
				_ = mw.credentialScopeFn("read_workspace")
			}
		}()
	}
	wg.Wait()
}

func TestSubagentFinishReasonDoesNotOverwriteRootStopReason(t *testing.T) {
	result := harness.RunResult{StopReason: "end_turn"}
	variant := &adk.MessageVariant{
		Role: schema.Assistant,
		Message: &schema.Message{
			Role:    schema.Assistant,
			Content: "child blocked",
			ResponseMeta: &schema.ResponseMeta{
				FinishReason: "refusal",
				Usage: &schema.TokenUsage{
					PromptTokens:            10,
					CompletionTokens:        5,
					TotalTokens:             15,
					PromptTokenDetails:      schema.PromptTokenDetails{CachedTokens: 4},
					CompletionTokensDetails: schema.CompletionTokensDetails{ReasoningTokens: 2},
				},
			},
		},
	}
	obs, err := consumeMessage(context.Background(), variant, &eventSink{}, &result, "child-researcher")
	if err != nil {
		t.Fatal(err)
	}
	if result.StopReason != "end_turn" {
		t.Fatalf("subagent overwrote root stop reason: %q", result.StopReason)
	}
	if obs.usage == nil || obs.usage.CachedTokens != 4 || obs.usage.ReasoningTokens != 2 {
		t.Fatalf("cached/reasoning tokens not preserved: %+v", obs.usage)
	}
}

func TestResponsesInputDefersImagesAfterToolOutputs(t *testing.T) {
	b64 := "iVBORw0KGgo="
	assistant := &schema.Message{
		Role: schema.Assistant,
		ToolCalls: []schema.ToolCall{{
			ID:   "call_1",
			Type: "function",
			Function: schema.FunctionCall{
				Name:      "read_file",
				Arguments: `{"path":"a.txt"}`,
			},
		}},
		AssistantGenMultiContent: []schema.MessageOutputPart{{
			Type:  schema.ChatMessagePartTypeImageURL,
			Image: &schema.MessageOutputImage{MessagePartCommon: schema.MessagePartCommon{Base64Data: &b64, MIMEType: "image/png"}},
		}},
	}
	toolMsg := schema.ToolMessage("file body", "call_1")
	items, err := responsesInput([]*schema.Message{schema.UserMessage("go"), assistant, toolMsg})
	if err != nil {
		t.Fatalf("responsesInput: %v", err)
	}
	var callIdx, outputIdx, imgUserIdx = -1, -1, -1
	for i, raw := range items {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		switch m["type"] {
		case "function_call":
			callIdx = i
		case "function_call_output":
			outputIdx = i
		case "message":
			if m["role"] == "user" && i > 0 {
				imgUserIdx = i
			}
		}
	}
	if callIdx < 0 || outputIdx != callIdx+1 || imgUserIdx <= outputIdx {
		t.Fatalf("expected function_call -> function_call_output -> image user message, got call=%d output=%d img=%d", callIdx, outputIdx, imgUserIdx)
	}
}
