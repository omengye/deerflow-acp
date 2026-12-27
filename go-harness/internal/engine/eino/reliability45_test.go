package eino

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/components/tool/utils"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestCommandStreakStopsBeforeNextModel(t *testing.T) {
	calls := 0
	command, err := utils.InferTool("execute", "inspect", func(context.Context, struct {
		Script string `json:"script"`
	}) (string, error) {
		calls++
		return fmt.Sprintf(`{"id":"%d","exitCode":0,"stdout":{"text":"unchanged"}}`, calls), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	fake := &scriptedModel{stream: func(_ context.Context, n int, _ []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
		return schema.StreamReaderFromArray(progressPair(fmt.Sprint(n), "execute", `{"script":"git status"}`, "unused")[:1]), nil
	}}
	engine := newTestEngine(t, Config{ChatModel: fake, Tools: []tool.BaseTool{command}, MaxIterations: 20, PermissionMode: harness.PermissionModeFullAccess})
	_, err = engine.Run(context.Background(), request("status"), nil, nil)
	if err == nil || !strings.Contains(err.Error(), "without completing") || fake.calls != commandStop || calls != commandStop {
		t.Fatalf("err=%v model=%d tool=%d", err, fake.calls, calls)
	}
	for _, m := range fake.seen[commandWarn] {
		if strings.Contains(m.Content, "Progress warning:") {
			return
		}
	}
	t.Fatal("no warning before stop")
}
func TestCommandStreakCompactedLargeSnapshot(t *testing.T) {
	var s progressState
	store := &capturedToolOutputs{}
	mw := &toolMiddleware{outputs: store, sink: &eventSink{}}
	for i := 0; i < 6; i++ {
		text := fmt.Sprintf(`{"state":"completed","id":"%d","pid":%d,"exitCode":0,"stdout":{"text":"%s"}}`, i, i, strings.Repeat("data", 4000))
		preview, err := mw.modelToolOutput(context.Background(), text, "execute")
		if err != nil || strings.Contains(readCoverage(preview, false, "execute"), "commandDigest") {
			t.Fatal(err)
		}
		advanceProgress(&s, append([]*schema.Message{schema.UserMessage("check")}, progressPair(fmt.Sprint(i), "execute", "{}", preview)...))
	}
	if s.CommandCount != 6 || s.Warning == "" {
		t.Fatal(s)
	}
	advanceProgress(&s, []*schema.Message{schema.UserMessage("change target")})
	if s.CommandCount != 0 || s.Warning != "" {
		t.Fatal(s)
	}
}

func TestCommandStreakAndCheckpoint(t *testing.T) {
	var s progressState
	history := []*schema.Message{schema.UserMessage("check status")}
	for i := 1; i <= commandStop; i++ {
		history = append(history, progressPair(fmt.Sprint(i), "execute", `{"script":"git status"}`, fmt.Sprintf(`{"id":"%d","startedAt":%d,"exitCode":0,"stdout":{"text":"clean"}}`, i, i))...)
		advanceProgress(&s, history)
		advanceProgress(&s, history)
		if s.CommandCount != i || (s.Warning != "") != (i >= commandWarn) || shouldStopWithoutProgress(s) != (i == commandStop) {
			t.Fatalf("i=%d %+v", i, s)
		}
		s.Warned = s.Warning != ""
		data, _ := json.Marshal(s)
		s = progressState{}
		if err := json.Unmarshal(data, &s); err != nil {
			t.Fatal(err)
		}
	}
	advanceProgress(&s, progressPair("changed", "execute", `{"script":"git status"}`, "changed"))
	if s.CommandCount != 1 || s.Warning != "" {
		t.Fatal(s)
	}
	for _, tc := range []struct{ request, tool string }{{"请重复执行 20 次", "execute"}, {"poll every 2 seconds", "bash"}, {"go", "task_wait"}, {"go", "write_file"}} {
		s = progressState{}
		history = []*schema.Message{schema.UserMessage(tc.request)}
		for i := 0; i < 24; i++ {
			history = append(history, progressPair(fmt.Sprint(i), tc.tool, "{}", "OK")...)
			advanceProgress(&s, history)
			if s.Warning != "" || shouldStopWithoutProgress(s) {
				t.Fatal(tc, s)
			}
		}
	}
}

func TestGoalFailureRecoveryRequiresMatchingReceipt(t *testing.T) {
	msgs := []*schema.Message{schema.ToolMessage("Tool failed: initial", "f"), schema.ToolMessage("ok", "s")}
	receipts := map[string]harness.ToolReceipt{"f": {ToolName: "execute", ArgumentsDigest: "a", AgentRecoverable: true, State: harness.ReceiptFailed}, "s": {ToolName: "execute", ArgumentsDigest: "a", State: harness.ReceiptCompleted}}
	if goalBlocked(msgs, receipts) || !goalBlocked(msgs[:1], receipts) || !goalBlocked(msgs, nil) {
		t.Fatal("unexpected recovery")
	}
	for _, failure := range []harness.ToolReceipt{
		{ToolName: "execute", ArgumentsDigest: "a", State: harness.ReceiptUncertain, AgentRecoverable: true},
		{ToolName: "execute", ArgumentsDigest: "a", State: harness.ReceiptFailed, FailureCode: "permission", AgentRecoverable: true},
		{ToolName: "execute", ArgumentsDigest: "b", State: harness.ReceiptFailed, AgentRecoverable: true},
		{ToolName: "execute", ArgumentsDigest: "a", State: harness.ReceiptFailed},
	} {
		receipts["f"] = failure
		if !goalBlocked(msgs, receipts) {
			t.Fatal(failure)
		}
	}
}
