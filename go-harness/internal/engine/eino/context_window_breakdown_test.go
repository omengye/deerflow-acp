package eino

import (
	"context"
	"testing"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestEstimateContextBreakdownClassifiesAllBuckets(t *testing.T) {
	messages := []*schema.Message{
		schema.SystemMessage("Core assistant instructions.\n# Skills System\nUse skills when helpful."),
		schema.UserMessage("Please inspect the report."),
		{Role: schema.Tool, ToolName: "skill", ToolCallID: "s1", Content: "Loaded skill workflow instructions."},
		{Role: schema.Tool, ToolName: "read_file", ToolCallID: "t1", Content: "row1,row2\n1,2"},
		schema.UserMessage("<previously_loaded_skill_context>\nPinned skill reminder.\n</previously_loaded_skill_context>"),
		{
			Role: schema.User,
			UserInputMultiContent: []schema.MessageInputPart{
				{Type: schema.ChatMessagePartTypeText, Text: "Look at this screenshot."},
				{Type: schema.ChatMessagePartTypeImageURL, Image: &schema.MessageInputImage{MessagePartCommon: schema.MessagePartCommon{URL: strPtr("https://example.invalid/a.png")}}},
			},
		},
	}
	tools := []*schema.ToolInfo{
		{Name: "read_file", Desc: "Read a workspace file"},
		{Name: "skill", Desc: "Load a skill from catalog"},
		{Name: "mcp_github_search", Desc: "Search GitHub issues"},
		{Name: "mcp_extra_tool", Desc: "Tagged MCP tool", Extra: map[string]any{"mcp": map[string]any{"server": "docs"}}},
	}

	got, err := estimateContextBreakdown(messages, tools, func(name string) bool {
		return name == "mcp_github_search"
	})
	if err != nil {
		t.Fatalf("estimateContextBreakdown: %v", err)
	}
	if got.System <= 0 {
		t.Fatalf("expected System > 0, got %+v", got)
	}
	if got.Skills <= 0 {
		t.Fatalf("expected Skills > 0, got %+v", got)
	}
	if got.ToolSchemas <= 0 {
		t.Fatalf("expected ToolSchemas > 0, got %+v", got)
	}
	if got.MCPToolSchemas <= 0 {
		t.Fatalf("expected MCPToolSchemas > 0, got %+v", got)
	}
	if got.History <= 0 {
		t.Fatalf("expected History > 0, got %+v", got)
	}
	if got.ToolOutputs <= 0 {
		t.Fatalf("expected ToolOutputs > 0, got %+v", got)
	}
	if got.Media != estimatedImageTokens {
		t.Fatalf("expected Media=%d, got %+v", estimatedImageTokens, got)
	}
}

func TestContextUsageIncludesBreakdownAndCompactionThreshold(t *testing.T) {
	fake := &scriptedModel{stream: func(_ context.Context, call int, _ []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
		if call == 0 {
			return schema.StreamReaderFromArray([]*schema.Message{{
				Role:      schema.Assistant,
				ToolCalls: []schema.ToolCall{{ID: "first", Type: "function", Function: schema.FunctionCall{Name: "read_workspace", Arguments: `{}`}}},
				ResponseMeta: &schema.ResponseMeta{
					Usage: &schema.TokenUsage{PromptTokens: 20, CompletionTokens: 5, TotalTokens: 25},
				},
			}}), nil
		}
		return schema.StreamReaderFromArray([]*schema.Message{{
			Role:    schema.Assistant,
			Content: "done",
			ResponseMeta: &schema.ResponseMeta{
				Usage: &schema.TokenUsage{PromptTokens: 60, CompletionTokens: 10, TotalTokens: 70},
			},
		}}), nil
	}}
	e := newTestEngine(t, Config{
		ChatModel:      fake,
		Model:          "fixture",
		Instruction:    "Lead system instruction.",
		Tools:          []tool.BaseTool{&recordingTool{}},
		ContextWindows: map[string]int{"fixture": 8192},
		Compaction:     harness.CompactionConfig{Enabled: true, KeepRecentMessages: 4},
	})
	input := request("context-breakdown")
	input.Session.Model = "fixture"
	var contextEvents []harness.ContextUsage
	result, err := e.Run(context.Background(), input, func(_ context.Context, event harness.RunEvent) error {
		if event.ContextUsage != nil {
			contextEvents = append(contextEvents, *event.ContextUsage)
		}
		return nil
	}, func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
		return harness.AllowOnce, nil
	})
	if err != nil || result.StopReason != "end_turn" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if len(contextEvents) != 1 {
		t.Fatalf("expected 1 context event, got %+v", contextEvents)
	}
	u := contextEvents[0]
	if u.Size != 8192 || u.Used != 70 {
		t.Fatalf("unexpected size/used: %+v", u)
	}
	if u.CompactionThreshold <= 0 || u.CompactionThreshold >= u.Size {
		t.Fatalf("expected valid CompactionThreshold within window, got %+v", u)
	}
	if u.OutputReserve <= 0 {
		t.Fatalf("expected OutputReserve > 0, got %+v", u)
	}
	if u.Breakdown == nil {
		t.Fatalf("expected non-nil Breakdown, got %+v", u)
	}
	if u.Breakdown.System <= 0 || u.Breakdown.History <= 0 || u.Breakdown.ToolOutputs <= 0 || u.Breakdown.ToolSchemas <= 0 {
		t.Fatalf("expected System, History, ToolOutputs, ToolSchemas > 0, got %+v", *u.Breakdown)
	}
}

func strPtr(s string) *string { return &s }
