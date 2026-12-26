package eino

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	einosession "github.com/cloudwego/eino/adk/session"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func TestProtocolHistoryRejectsForeignOrEditedReasoning(t *testing.T) {
	for _, api := range []harness.ModelAPI{"", harness.ModelAPIResponses} {
		s := ModelCatalog{API: api, BaseURL: "https://provider.invalid/v1"}
		h := newProtocolHistory(s, "model", "one")
		input := append([]*schema.Message{schema.UserMessage("request")}, progressPair("call", "read_file", "{}", "result")[0])
		input[1].ReasoningContent = "reason"
		if api != "" {
			input[1].Extra = map[string]any{responsesOutputKey: `[{"type":"reasoning","encrypted_content":"xyz"}]`}
		}
		bound := h.project(input, true)
		if !privateHistory(h.project(bound, false)[1]) {
			t.Fatal("unchanged history rejected")
		}
		if input[1].Extra[replayKey] != nil {
			t.Fatal("mutated native output")
		}
		for _, other := range []*protocolHistory{newProtocolHistory(s, "changed", "one"), newProtocolHistory(s, "model", "branch"), newProtocolHistory(ModelCatalog{BaseURL: "https://other.invalid"}, "model", "one")} {
			if privateHistory(other.project(bound, false)[1]) {
				t.Fatal("stale replay")
			}
		}
		edited := append([]*schema.Message(nil), bound...)
		edited[0] = schema.UserMessage("compacted")
		if privateHistory(h.project(edited, false)[1]) {
			t.Fatal("edited prefix")
		}
		edited[0] = bound[0]
		edited[1] = copyExtra(bound[1])
		edited[1].Content = "edited"
		stripped := h.project(edited, false)
		if privateHistory(stripped[1]) || stripped[1].ToolCalls[0].ID != "call" || !privateHistory(bound[1]) {
			t.Fatal("edited answer or identity")
		}
		if privateHistory(auxiliaryInput(bound)[1]) {
			t.Fatal("cross-purpose leak")
		}
	}
}

type signedSDK struct{ *scriptedModel }

func (*signedSDK) RequiresThinkingSignature() bool { return true }

func TestThinkingSignatureNativeHistoryReopen(t *testing.T) {
	dir := t.TempDir()
	adapter := &signedSDK{&scriptedModel{stream: func(ctx context.Context, n int, input []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
		if n == 0 {
			m := schema.AssistantMessage("first answer", nil)
			m.AssistantGenMultiContent = []schema.MessageOutputPart{{Type: schema.ChatMessagePartTypeReasoning, Reasoning: &schema.MessageOutputReasoning{Text: "private", Signature: "signed-block"}}}
			return schema.StreamReaderFromArray([]*schema.Message{m}), nil
		}
		return textStream("done"), nil
	}}}
	for _, id := range []string{"first", "second", "switch"} {
		store, err := einosession.NewFileStore[*schema.Message](dir, nil)
		if err != nil {
			t.Fatal(err)
		}
		name := "signed"
		if id == "switch" {
			name = "other"
		}
		e := newTestEngine(t, Config{Model: name, ChatModel: adapter, SessionStore: store, Budget: harness.DefaultBudgetLimits()})
		req := request(id)
		req.Input[0].Text = id
		if _, err = e.Run(t.Context(), req, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	var signed int
	for _, m := range adapter.seen[1] {
		for _, p := range m.AssistantGenMultiContent {
			if p.Reasoning != nil && p.Reasoning.Signature == "signed-block" && m.Extra[replayKey] != nil {
				signed++
			}
		}
	}
	if signed != 1 {
		t.Fatalf("exact prefix after reopen has %d signed blocks", signed)
	}
	for _, m := range adapter.seen[2] {
		if privateHistory(m) {
			t.Fatal("signed history crossed the model switch")
		}
	}
}

func TestThinkingSignatureRequiresAdapterAndExactPrefix(t *testing.T) {
	m := schema.AssistantMessage("result", nil)
	m.AssistantGenMultiContent = []schema.MessageOutputPart{{Type: schema.ChatMessagePartTypeReasoning, Reasoning: &schema.MessageOutputReasoning{Text: "private", Signature: "opaque"}}}
	in := []*schema.Message{schema.UserMessage("request"), m}
	regular := newProtocolHistory(ModelCatalog{}, "chat", "s")
	if privateHistory(regular.project(in, true)[1]) {
		t.Fatal("unexpected native signature replay")
	}
	signed := newProtocolHistory(ModelCatalog{DefaultModel: &signedSDK{}, ChatModelInjected: true}, "signed", "s")
	bound := signed.project(in, true)
	if !privateHistory(signed.project(bound, false)[1]) {
		t.Fatal("signature lost on exact prefix")
	}
	bound[0] = schema.UserMessage("modified")
	if privateHistory(signed.project(bound, false)[1]) {
		t.Fatal("stale signature replay")
	}
	if m.AssistantGenMultiContent[0].Reasoning.Signature != "opaque" {
		t.Fatal("mutated original")
	}
	many := make([]*schema.Message, 33)
	for i := range many {
		many[i] = m
	}
	if signatureStart(many) != 1 {
		t.Fatal("count bound")
	}
	m.AssistantGenMultiContent[0].Reasoning.Signature = strings.Repeat("s", 65537)
	if privateHistory(signed.project(in, true)[1]) {
		t.Fatal("size bound")
	}
}

func TestSchemaBoundArgumentRepair(t *testing.T) {
	read := &schema.ToolInfo{Name: "read_file", ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{"path": {Type: schema.String, Required: true}, "limit": {Type: schema.Integer}})}
	call := schema.ToolCall{ID: "call", Type: "function", Function: schema.FunctionCall{Name: "read_file", Arguments: `{"path":"a.go","limit":"12"}`}}
	tools := []*schema.ToolInfo{read}
	got, ok := repairArguments(call, tools)
	if !ok || !strings.Contains(got, `"limit":12`) {
		t.Fatal(got)
	}
	if _, ok = repairArguments(call, nil); ok {
		t.Fatal("unbound tool")
	}
	if _, ok = repairArguments(call, append(tools, read)); ok {
		t.Fatal("ambiguous tool identity")
	}
	for _, raw := range []string{`{"path":"hi","limit":"2"`, `{"limit":"10"}`, `{"path":"a","limit":"01"}`, `{"path":"a","path":"b","limit":"3"}`, `{"path":"a","limit":"1","auth":true}`, `{"path":"a","limit":"1e3"}`} {
		call.Function.Arguments = raw
		if _, ok = repairArguments(call, tools); ok {
			t.Fatal(raw)
		}
	}
	if uniqueJSON(`{"a":[{"x":1,"\u0078":2}]}`) {
		t.Fatal("nested duplicate accepted")
	}
	call.Function.Name = "execute_command"
	call.Function.Arguments = `{"limit":"2","path":"foo"}`
	if _, ok = repairArguments(call, tools); ok {
		t.Fatal("command repaired")
	}
}
func TestRepairedToolArgumentsReachPermissionAndExecutionTogether(t *testing.T) {
	for _, value := range []string{"```json\n{\"value\":\"x\"}\n```", `"{\"value\":\"x\"}"`} {
		fake := &scriptedModel{stream: func(ctx context.Context, call int, input []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
			if call > 0 {
				return textStream("done"), nil
			}
			return schema.StreamReaderFromArray([]*schema.Message{schema.AssistantMessage("", []schema.ToolCall{{ID: "p1", Type: "function", Function: schema.FunctionCall{Name: "read_workspace", Arguments: value}}})}), nil
		}}
		recorder := &recordingTool{}
		engine := newTestEngine(t, Config{ChatModel: fake, Tools: []tool.BaseTool{recorder}, Budget: harness.DefaultBudgetLimits(), PermissionMode: harness.PermissionModeAsk})
		var approved, stored string
		_, err := engine.Run(t.Context(), request("repair"), func(_ context.Context, e harness.RunEvent) error {
			if e.Kind == "tool_start" && e.ToolCallID == "p1" {
				stored = string(e.Arguments)
			}
			return nil
		}, func(_ context.Context, r harness.PermissionRequest) (harness.PermissionDecision, error) {
			approved = string(r.Arguments)
			return harness.AllowOnce, nil
		})
		if err != nil || recorder.calls.Load() != 1 || approved != `{"value":"x"}` || stored != approved || fake.calls != 2 {
			t.Fatalf("err=%v calls=%d model=%d approval=%q event=%q", err, recorder.calls.Load(), fake.calls, approved, stored)
		}
	}
}
func TestGapOnlyRanksKnownCandidatesAndReservesNextCall(t *testing.T) {
	w := workEvidence{IDs: []string{"user main.go", "user task.go"}}
	fake := &scriptedModel{stream: func(_ context.Context, n int, _ []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
		if n == 0 {
			return textStream("[0]"), nil
		}
		return textStream(`["injected.go"]`), nil
	}}
	b := &runBudget{startedAt: time.Now(), limits: harness.BudgetLimits{MaxModelCalls: 3, MaxTokens: 50000}}
	tm := &trackedModel{inner: fake, io: newRunIO(t.Context()), budget: b, sink: &eventSink{request: request("gap")}, purpose: "gap"}
	w.rankGaps(t.Context(), tm, "use main.go and task.go")
	if fake.calls != 0 {
		t.Fatal("called model with no gaps")
	}
	w.rankGaps(t.Context(), tm, "use task.go")
	if fake.calls != 1 || w.IDs[1] != "user main.go" {
		t.Fatal(w, fake.calls)
	}
	w.rankGaps(t.Context(), tm, "none")
	w.rankGaps(t.Context(), tm, "none")
	if fake.calls != 2 || strings.Contains(strings.Join(w.IDs, " "), "injected") {
		t.Fatal("fabrication or spent last call", w, fake.calls)
	}
}
func TestAuxiliaryRoutingCapacityAndFallback(t *testing.T) {
	t.Setenv("DEERFLOW_MODEL_GAP_PASS", "")
	t.Setenv("DEERFLOW_TOOL_MODEL", "small")
	t.Setenv("DEERFLOW_MEMORY_MODEL", "")
	t.Setenv("DEERFLOW_SUMMARY_MODEL", "")
	engine := &Engine{}
	main := &trackedModel{modelName: "main", contextWindow: 32000, inner: &scriptedModel{}, media: &mediaProjection{model: "main"}}
	snap := ModelCatalog{Model: "main", ModelRoutes: map[string]harness.ModelRoute{"small": {Provider: "openai", BaseURL: "https://example.invalid/v1", APIKey: "fixture", Model: "small-wire"}}, ContextWindows: map[string]int{"small": 8192}}
	summary, _ := engine.summaryModels(t.Context(), snap, main)
	if summary.modelName != "main" {
		t.Fatal("small summary window")
	}
	memory := engine.auxiliary(t.Context(), snap, main, "memory")
	if memory.modelName != "small" || memory.nativeEndpoint || memory.media.model != "small" || main.media.model != "main" {
		t.Fatal("route or capability leakage", memory.modelName)
	}
	snap.ContextWindows["small"] = 32000
	summary, route := engine.summaryModels(t.Context(), snap, main)
	if summary.modelName != "main" || route.gap == nil || route.gap.modelName != "small" {
		t.Fatal("a compatible tool model must only run the optional gap pass")
	}
	t.Setenv("DEERFLOW_SUMMARY_MODEL", "small")
	summary, _ = engine.summaryModels(t.Context(), snap, main)
	if summary.modelName != "small" {
		t.Fatal("explicit legacy summary override ignored")
	}
	t.Setenv("DEERFLOW_MEMORY_MODEL", "absent")
	if tm := engine.auxiliary(t.Context(), snap, main, "memory"); tm.modelName != "main" {
		t.Fatal("unknown alias")
	}
	raw, _ := json.Marshal(harness.ModelTiming{Purpose: memory.purpose})
	if !strings.Contains(string(raw), "memory") {
		t.Fatal("missing purpose")
	}
}

func TestAuxiliaryOptionalCallsRequireDistinctConfiguredModel(t *testing.T) {
	for _, name := range []string{"DEERFLOW_TOOL_MODEL", "DEERFLOW_MEMORY_MODEL", "DEERFLOW_SUMMARY_MODEL", "DEERFLOW_MODEL_GAP_PASS"} {
		t.Setenv(name, "")
	}
	ctx := t.Context()
	engine := &Engine{}
	main := &trackedModel{modelName: "main", inner: &scriptedModel{}}
	snap := ModelCatalog{Model: "main", Provider: "openai", BaseURL: "https://host.invalid/v1", ModelRoutes: map[string]harness.ModelRoute{
		"same": {Model: "main", Provider: "openai", BaseURL: "https://host.invalid/v1/"},
		"fast": {Model: "main", Provider: "openai", BaseURL: "https://other.invalid/v1", APIKey: "fixture"},
	}}
	for _, name := range []string{"", "main", "same", "missing", "fast"} {
		snap.AuxiliaryModel = name
		summary, route := engine.summaryModels(ctx, snap, main)
		rewrite := engine.optionalAuxiliary(ctx, snap, main, "query_rewrite")
		want := name == "fast"
		if summary.inner != main.inner || (route.gap != nil) != want || (rewrite != nil) != want {
			t.Fatalf("incorrect automatic selection for %q", name)
		}
		if want {
			for _, purpose := range []string{"classification", "memory"} {
				if got := engine.auxiliary(ctx, snap, main, purpose); got.modelName != name || got.purpose != purpose {
					t.Fatal("lost configured alias", purpose)
				}
			}
		}
	}
	t.Setenv("DEERFLOW_MODEL_GAP_PASS", "off")
	if _, route := engine.summaryModels(ctx, snap, main); route.gap != nil {
		t.Fatal("explicit off ignored")
	}
	snap.ChatModelInjected = true
	if engine.optionalAuxiliary(ctx, snap, main, "query_rewrite") != nil {
		t.Fatal("injected route crossed the model boundary")
	}
}
