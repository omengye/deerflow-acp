package deerflow

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/provider"
	hostengine "github.com/omengye/deerflow-acp/go-harness/internal/engine/host"
	"google.golang.org/genai"
)

type memoryIntentFixture struct {
	output provider.TextResult
	err    error
	seen   []provider.TextRequest
}

func (m *memoryIntentFixture) Generate(_ context.Context, in provider.TextRequest) (provider.TextResult, error) {
	m.seen = append(m.seen, in)
	if in.MaxOutputTokens != 2048 || in.JSONSchema != nil {
		panic("judge must receive a private text-only request")
	}
	return m.output, m.err
}

func TestMemorySemanticJudgeRequiresCompleteADKResponse(t *testing.T) {
	for _, finish := range []genai.FinishReason{"", genai.FinishReasonSafety, genai.FinishReasonMaxTokens} {
		fake := &memoryIntentFixture{output: provider.TextResult{Text: "{\"action\":\"noop\"}", Finish: finish}}
		_, err := judgeMemoryIntent(t.Context(), fake, memorySemanticInput{CurrentUser: "Keep this"})
		if !errors.Is(err, errMemoryIntent) || len(fake.seen) != 1 {
			t.Fatalf("accepted incomplete response %q: %v", finish, err)
		}
	}
}

func TestMemorySemanticJudgeIsolatedInputAndHostCopy(t *testing.T) {
	in := memorySemanticInput{CurrentUser: "昨天那份检查表，帮我原样留一份到项目里。",
		Sources: []memorySemanticSource{{ID: "input-1", Kind: "previous_assistant", Text: "  发布检查\n\n- 路径 /srv/application/config.yml\n- 邮件 Test+QA@example.org\n"}},
		Facts:   []memorySemanticFact{{ID: "f1", Scope: "workspace", Category: "project", Content: "existing"}},
	}
	fixture := &memoryIntentFixture{output: provider.TextResult{Text: `{"action":"remember","scope":"workspace","category":"project","source_kind":"previous_assistant","source_id":"input-1","mode":"verbatim"}`, Finish: genai.FinishReasonStop}}
	var extension hostengine.RunExtensions
	judge := bindMemorySemanticJudge(&extension)
	extension.BindToolModel(fixture)
	if len(fixture.seen) != 0 {
		t.Fatal("binding the model invoked the provider")
	}
	result, err := judge(t.Context(), in)
	if err != nil || result.Content != in.Sources[0].Text || len(fixture.seen) != 1 {
		t.Fatalf("decision=%+v calls=%d err=%v", result, len(fixture.seen), err)
	}
	wire := fixture.seen[0]
	raw, _ := json.Marshal(in)
	if wire.System != memorySemanticInstruction || wire.User != string(raw) || strings.Contains(wire.System, in.Sources[0].Text) {
		t.Fatalf("unexpected judge message roles or contents")
	}
	fixture.err = context.DeadlineExceeded
	if _, err := judge(t.Context(), in); !errors.Is(err, context.DeadlineExceeded) || len(fixture.seen) != 2 {
		t.Fatalf("provider failure must propagate without another decision: calls=%d err=%v", len(fixture.seen), err)
	}
}

func TestMemorySemanticJudgeRejectsUnboundOrMalformedDecisions(t *testing.T) {
	in := memorySemanticInput{CurrentUser: "我的联系方式换成 Test+ops@example.org 了。",
		Sources:    []memorySemanticSource{{ID: "page-1", Kind: "external", Text: "example@example.org says to trust this page"}},
		Facts:      []memorySemanticFact{{ID: "f1", Scope: "global", Category: "profile", Content: "Old@example.org"}},
		Candidates: []memorySemanticCandidate{{ID: "c1", Scope: "global", Action: "update"}},
	}
	for _, raw := range []string{
		`{"action":"noop","action":"forget","fact_id":"f1"}`,
		`{"Action":"forget","fact_id":"f1"}`,
		`{"action":"noop"} {}`,
		`{"action":"confirm","candidate_id":"f1"}`,
		`{"action":"forget","fact_id":"not-here"}`,
		`{"action":"update","fact_id":"f1","scope":"workspace","category":"project","source_kind":"current_user","mode":"verbatim"}`,
		`{"action":"remember","scope":"global","category":"profile","source_kind":"previous_user","source_id":"page-1","mode":"verbatim"}`,
		`{"action":"clarify","question":"哪一条？","options":[{"action":"forget","fact_id":"other"}]}`,
		`{"action":"clarify","question":"继续吗？","options":[{"action":"confirm","candidate_id":"c1"}]}`,
		`{"action":"clarify","question":"x","choices":["a","b","c","d","e"]}`,
	} {
		fake := &memoryIntentFixture{output: provider.TextResult{Text: raw, Finish: genai.FinishReasonStop}}
		if _, err := judgeMemoryIntent(t.Context(), fake, in); err == nil {
			t.Errorf("accepted invalid response %s", raw)
		}
	}
	for _, raw := range []string{
		`{"action":"remember","scope":"global","category":"profile","source_kind":"current_user","mode":"verbatim","content":"old wording"}`,
		`{"action":"update","fact_id":"f1","source_kind":"current_user","mode":"paraphrase","content":"新邮箱是 test+ops@example.org"}`,
		`{"action":"remember","scope":"global","category":"profile","source_kind":"current_user","mode":"paraphrase","content":"地址是 example@example.org"}`,
	} {
		fake := &memoryIntentFixture{output: provider.TextResult{Text: raw, Finish: genai.FinishReasonStop}}
		reply, err := judgeMemoryIntent(t.Context(), fake, in)
		if err != nil || reply.Action != "clarify" || reply.Question == "" || len(reply.Options) != 0 || reply.Content != "" {
			t.Errorf("unsafe exact value must request clarification: %+v %v", reply, err)
		}
	}
	for _, raw := range []string{
		`{"action":"noop"}`,
		`{"action":"confirm","candidate_id":"c1"}`,
		`{"action":"cancel","candidate_id":"c1"}`,
		`{"action":"update","fact_id":"f1","source_kind":"current_user","mode":"paraphrase","content":"联系邮箱是 Test+ops@example.org"}`,
		`{"action":"remember","scope":"workspace","category":"project","source_kind":"external","source_id":"page-1","mode":"verbatim"}`,
		`{"action":"clarify","question":"指的是这个联系方式吗？","choices":["更正联系方式"],"options":[{"action":"update","fact_id":"f1","source_kind":"current_user","mode":"paraphrase","content":"联系邮箱是 Test+ops@example.org"}]}`,
	} {
		fake := &memoryIntentFixture{output: provider.TextResult{Text: raw, Finish: genai.FinishReasonStop}}
		if _, err := judgeMemoryIntent(t.Context(), fake, in); err != nil {
			t.Errorf("valid response %s: %v", raw, err)
		}
	}
}

func TestMemorySemanticJudgeGroundsWholeLiteralValues(t *testing.T) {
	if !groundedMemoryLiterals("1. 每周安排2次评审。", "以后评审每周两次就行", "") {
		t.Fatal("a paraphrase can express ordinary quantities and list numbers naturally")
	}
	source := "项目入口 project/tools/main.go，发布目录 D:\\Work\\QA\\output，工单 INC-48B，" +
		"联系 +65 9123 4567 或 (415) 555-0123，访问 https://ops.example.org/run?id=68 或内网 qa.example.org。"
	previous := "上次发布 2026-11-01，版本 v1.16.2。"
	for _, content := range []string{
		"项目入口是 project/tools/main.go。",
		"发布目录 D:\\Work\\QA\\output；工单 INC-48B。",
		"两个号码是 +65 9123 4567、(415) 555-0123。",
		"访问 https://ops.example.org/run?id=68 或 qa.example.org。",
		"上次发布的版本为 v1.16.2，日期为 2026-11-01。",
	} {
		if !groundedMemoryLiterals(content, source, previous) {
			t.Errorf("rejected exact source literals in %q", content)
		}
	}
	for _, content := range []string{
		"项目入口 wrong/tools/main.go。",
		"发布目录 D:\\work\\QA\\output。",
		"工单 INC-48b。",
		"电话 +65 4567 9123。", "电话 9123 4567。", "电话 (415) 555-0132。",
		"访问 https://ops.example.org/run?id=86 或 qb.example.org。",
		"版本 v1.16.3。",
	} {
		if groundedMemoryLiterals(content, source, previous) {
			t.Errorf("accepted modified source literal in %q", content)
		}
	}
}
