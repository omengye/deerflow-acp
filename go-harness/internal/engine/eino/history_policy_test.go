package eino

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/cloudwego/eino/adk"
	einosession "github.com/cloudwego/eino/adk/session"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/testutil"
	"github.com/omengye/deerflow-acp/go-harness/internal/tools"
)

func TestHistoryBatchSurvivesNativeReopen(t *testing.T) {
	t.Setenv("DEERFLOW_MODEL_BATCH_CLEANUP", "1")
	dir, cwd := t.TempDir(), testutil.CanonicalTempDir(t)
	for i := range 7 {
		if err := os.WriteFile(filepath.Join(cwd, fmt.Sprintf("page%d", i)), []byte(strings.Repeat("abcd", 900)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	m := &scriptedModel{stream: func(_ context.Context, n int, _ []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
		if n >= 7 {
			return textStream("finished"), nil
		}
		call := schema.ToolCall{ID: fmt.Sprintf("read-%d", n), Type: "function", Function: schema.FunctionCall{Name: "read_file", Arguments: fmt.Sprintf(`{"path":"page%d"}`, n)}}
		return schema.StreamReaderFromArray([]*schema.Message{schema.AssistantMessage("", []schema.ToolCall{call})}), nil
	}}
	received := 0
	for _, turn := range []string{"first", "reopen"} {
		store, err := einosession.NewFileStore[*schema.Message](dir, nil)
		if err != nil {
			t.Fatal(err)
		}
		e := newTestEngine(t, Config{ChatModel: m, Model: "fixture", SessionStore: store, ToolFactory: tools.WorkspaceFactory, PermissionMode: harness.PermissionModeFullAccess})
		req := request(turn)
		req.Session.CWD = cwd
		_, err = e.Run(t.Context(), req, func(_ context.Context, event harness.RunEvent) error {
			if event.Kind == "tool_end" && len(event.Content) > 0 && strings.Contains(event.Content[0].Text, strings.Repeat("abcd", 900)) {
				received++
			}
			return nil
		}, nil)
		if err != nil || received != 7 {
			t.Fatalf("%s received=%d err=%v", turn, received, err)
		}
		cleaned, retained := 0, 0
		for _, msg := range m.seen[len(m.seen)-1] {
			if msg.Role != schema.Tool {
				continue
			}
			if msg.Extra[cleanedKey] == true && strings.Contains(msg.Content, "visible=none") {
				cleaned++
			} else if strings.Contains(msg.Content, "abcd") {
				retained++
			}
		}
		if cleaned != 4 || retained != 3 {
			t.Fatalf("%s cleaned=%d retained=%d", turn, cleaned, retained)
		}
		// A new engine with cleanup off must still see the stored replacement.
		t.Setenv("DEERFLOW_MODEL_BATCH_CLEANUP", "0")
	}
}

func TestHandoffAcrossContinuationAndRevision(t *testing.T) {
	w := collectWork([]*schema.Message{schema.UserMessage("修复 release/blue 中的错误，不要发布")})
	w = collectWork([]*schema.Message{workSummary("summary", w), schema.UserMessage("请继续")})
	if !strings.Contains(w.Goal, "修复") || !strings.Contains(w.Latest, "请继续") {
		t.Fatal(w)
	}
	w = collectWork([]*schema.Message{workSummary("summary", w), schema.UserMessage("改用 release/green，禁止推送")})
	next := workSummary("release/blue", w)
	w = collectWork([]*schema.Message{next, schema.UserMessage("keep going")})
	if !strings.Contains(w.Goal, "release/green") || strings.Contains(next.Content, "release/blue") {
		t.Fatal(next.Content, w)
	}
}

func TestHistoryBatchHonestCoverage(t *testing.T) {
	output := strings.Repeat("中文😀", 4000)
	store := &capturedToolOutputs{}
	mw := &toolMiddleware{outputs: store, sink: &eventSink{request: request("reads")}}
	preview, err := mw.modelToolOutput(t.Context(), output)
	if err != nil || !utf8.ValidString(preview) || !strings.Contains(preview, "coverage [0,3070) + [38976,40000)") {
		t.Fatalf("incorrect UTF-8 ranges %v %.170s", err, preview)
	}
	var input []*schema.Message
	for i := range 7 {
		input = append(input, progressPair(fmt.Sprint(i), "read_file", "{}", preview)...)
	}
	input = append(input, progressPair("write", "write_file", "{}", strings.Repeat("irreversible", 300))...)
	if _, changed := batchObservations(input[:12]); changed {
		t.Fatal("churned early prefix")
	}
	out, ok := batchObservations(input)
	if !ok || len(out) != len(input) {
		t.Fatal("did not clean a complete batch")
	}
	for i := range 7 {
		m := out[2*i+1]
		if m.ToolCallID != out[2*i].ToolCalls[0].ID || input[2*i+1].Content != preview {
			t.Fatal("lost original pair")
		}
		if i < 4 {
			if !strings.Contains(m.Content, "large-result") || !strings.Contains(m.Content, "visible=none") || strings.Contains(m.Content, "中文") {
				t.Fatal(m.Content)
			}
		} else if m.Content != preview || !strings.Contains(m.Extra[coverageKey].(string), "visible=[0,") {
			t.Fatal("lost recent evidence")
		}
	}
	if _, again := batchObservations(out); again || out[len(out)-1].Content != input[len(input)-1].Content {
		t.Fatal("repeated cleanup or removed effect")
	}
	if v := cleanObservation(schema.ToolMessage("not saved", "id"), true).Content; strings.Contains(v, "read_tool_output") {
		t.Fatal(v)
	}
}
func TestHandoffAcrossThreeSummariesAndCorrection(t *testing.T) {
	input := []*schema.Message{schema.SystemMessage("policy"), schema.UserMessage("实施 TASK-232，分支 feature/blue，版本 v1.2.3，不要发布。\npassword=do-not-copy"), schema.AssistantMessage("下一步运行集成测试", nil)}
	input = append(input, progressPair("write-45", "write_file", `{"path":"service/config.go"}`, "written /work/service/config.go")...)
	input = append(input, progressPair("pending-1", "task", "{}", "pending approval, no receipt")...)
	for i := range 3 {
		input = append(input, progressPair(fmt.Sprint(i), "read_file", "{}", "read")...)
		var err error
		input, err = finalizeCompaction(input, schema.AssistantMessage("short summary", nil), 2)
		if err != nil {
			t.Fatal(err)
		}
		msg := input[1]
		for _, want := range []string{"TASK-232", "feature/blue", "v1.2.3", "不要发布", "config.go", "write-45", "pending approval", "下一步运行集成测试"} {
			if !strings.Contains(msg.Content, want) {
				t.Fatalf("round %d lost %q in %s", i, want, msg.Content)
			}
		}
		raw, _ := json.Marshal(msg)
		if strings.Contains(string(raw), "do-not-copy") || len(msg.Content) > maxSummaryBytes {
			t.Fatal("unbounded or leaked")
		}
	}
	update := schema.UserMessage("纠正，改用 release/green v2.5.0，禁止推送")
	update.Extra = map[string]any{steeringSequenceKey: "24"}
	input = append(input, update)
	w := collectWork(input)
	if got := strings.Join(w.IDs, " "); strings.Contains(got, "feature/blue") || strings.Contains(got, "v1.2.3") || !strings.Contains(got, "v2.5.0") || !strings.Contains(got, "steer#24") {
		t.Fatal(got)
	}
	if len(w.Effects) != 2 || strings.Contains(strings.Join(w.Constraints, " "), "不要发布") {
		t.Fatalf("lost effects or retained old rule %+v", w)
	}
}
func TestObservationEvidenceAndCoverage(t *testing.T) {
	sink := &eventSink{request: request("evidence"), active: map[string]string{}, finished: map[string]bool{}}
	if err := sink.emit(t.Context(), harness.RunEvent{Kind: "tool_end", ToolName: "write_file", ToolCallID: "write", Status: "failed"}); err != nil {
		t.Fatal(err)
	}
	input := progressPair("write", "write_file", "{}", "success text from tool")
	input = append(input, progressPair("p1", "write_todos", "{}", `[{"content":"next item","status":"in_progress"},{"content":"done item","status":"completed"}]`)...)
	input = append(input, progressPair("read", "read_file", "{}", `{"startLine":6,"endLine":8,"totalLines":100,"content":"abc"}`)...)
	h := &observationHistory{sink: sink}
	_, state, err := h.BeforeModelRewriteState(t.Context(), &adk.ChatModelAgentState{Messages: input}, nil)
	if err != nil {
		t.Fatal(err)
	}
	w := collectWork(state.Messages)
	if !strings.Contains(w.Effects[0], "effects uncertain") || len(w.Plan) != 2 || !strings.Contains(w.Plan[0], "in_progress") {
		t.Fatalf("%+v", w)
	}
	page := state.Messages[5]
	if !strings.Contains(page.Extra[coverageKey].(string), "lines6-8/100") || !strings.Contains(cleanObservation(page, true).Content, "visible=none") {
		t.Fatal(page)
	}
}
func TestCompactionPauseRequiresComparableUsageAndGrowth(t *testing.T) {
	m := &guardedCompaction{model: "main"}
	state := &adk.ChatModelAgentState{Messages: []*schema.Message{schema.SystemMessage("fixed"), schema.UserMessage("summary"), schema.UserMessage("continue")}}
	state.Messages[1].Extra = map[string]any{handoffKey: "{}"}
	ctx := context.WithValue(t.Context(), compactionBaselineKeyType{}, baselineContext{"main", fixedOverhead(state), nil})
	stampBaseline(ctx, state.Messages, state.Messages)
	msg := schema.AssistantMessage("step", nil)
	state.Messages = append(state.Messages, msg)
	if m.pause(state) {
		t.Fatal("absent usage suppressed compression")
	}
	msg.ResponseMeta = &schema.ResponseMeta{Usage: &schema.TokenUsage{PromptTokens: 20000}}
	if !m.pause(state) {
		t.Fatal("no pause after a low-yield summary")
	}
	m.model = "different"
	if m.pause(state) {
		t.Fatal("reused incomparable numbers")
	}
	m.model = "main"
	state.Messages = append(state.Messages, schema.ToolMessage(strings.Repeat("words ", 9000), "next"))
	if m.pause(state) {
		t.Fatal("growth ignored")
	}
}
func TestHistoricalImageOffloadAndExplicitDependency(t *testing.T) {
	ref, _ := testImageAsset(t)
	var messages []*schema.Message
	for i := range 12 {
		ref.ID = fmt.Sprintf("image-id-%02d", i)
		ref.Name = fmt.Sprintf("demo-%02d.png", i)
		part, err := imageReference(ref)
		if err != nil {
			t.Fatal(err)
		}
		messages = append(messages, &schema.Message{Role: schema.User, UserInputMultiContent: []schema.MessageInputPart{part}})
	}
	messages = append(messages, schema.UserMessage("compare demo-01.png with the latest image"))
	data, _ := json.Marshal(messages)
	var clone []*schema.Message
	_ = json.Unmarshal(data, &clone)
	if err := offloadImages(clone, ref.SessionID); err != nil {
		t.Fatal(err)
	}
	for i := range 12 {
		p := clone[i].UserInputMultiContent[0]
		if (p.Image != nil) != (i == 1 || i >= 8) || messages[i].UserInputMultiContent[0].Image == nil {
			t.Fatal(i)
		}
		if p.Image == nil && !strings.Contains(p.Text, fmt.Sprintf("image-id-%02d", i)) {
			t.Fatal("missing reference")
		}
	}
	if err := offloadImages(messages, "other-session"); err == nil {
		t.Fatal("foreign reference bypassed checks")
	}
}
func TestActionOnlyExclusionsAndSingleRetry(t *testing.T) {
	reply := schema.AssistantMessage("我现在修改配置。", nil)
	for _, q := range []string{"仅分析不要修改", "如何修改？", "修复之前先等待授权", "取消修改"} {
		if actionOnly([]*schema.Message{schema.UserMessage(q)}, reply) {
			t.Fatal(q)
		}
	}
	in := []*schema.Message{schema.UserMessage("请修改配置")}
	if !actionOnly(in, reply) || actionOnly(append(in, schema.ToolMessage("done", "x")), reply) {
		t.Fatal("failed action classification")
	}
	if actionOnly(in, schema.AssistantMessage("我会修改，是否允许？", nil)) {
		t.Fatal("question")
	}
	fake := &scriptedModel{stream: func(ctx context.Context, n int, input []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
		return textStream("我现在修改配置。"), nil
	}}
	engine := newTestEngine(t, Config{ChatModel: fake, Budget: harness.DefaultBudgetLimits()})
	req := request("action")
	req.Input[0].Text = "请修改配置"
	if _, err := engine.Run(t.Context(), req, nil, nil); err != nil || fake.calls != 2 {
		t.Fatalf("retry count=%d, err=%v", fake.calls, err)
	}
}
