package provider

import (
	"bytes"
	"strings"
	"testing"

	"google.golang.org/genai"
)

func TestEmptyAssistantTurnRequiresExplicitCompletedEvidence(t *testing.T) {
	const delta = `"role":"assistant","content":""`
	const first = `data: {"id":"response","choices":[{"index":0,"delta":{` + delta + `},"finish_reason":"stop"}]}` + "\n\n"
	const tail = `data: {"id":"response","choices":[],"usage":{"prompt_tokens":16,"completion_tokens":8,"total_tokens":24}}` + "\n\n"
	const done = "data: [DONE]\n\n"
	const wire = first + tail + done
	a := attempt{stream: true, raw: *bytes.NewBufferString(wire)}
	r := a.emptyAssistantTurn()
	if r == nil || !r.TurnComplete || r.FinishReason != genai.FinishReasonStop || r.UsageMetadata == nil || r.UsageMetadata.TotalTokenCount != 24 || r.Content == nil || len(r.Content.Parts) != 0 {
		t.Fatalf("empty finish=%+v", r)
	}
	for k, body := range map[string]string{
		"empty":              "",
		"tail_only":          tail + done,
		"no_stop":            strings.Replace(wire, `"stop"`, `null`, 1),
		"missing_usage":      first + done,
		"no_done":            first + tail,
		"null":               strings.Replace(wire, delta, `"role":"assistant","content":null`, 1),
		"absent":             strings.Replace(wire, delta, `"role":"assistant"`, 1),
		"duplicate":          strings.Replace(wire, delta, delta+`,"content":""`, 1),
		"tool":               strings.Replace(wire, delta, delta+`,"tool_calls":[]`, 1),
		"thought":            strings.Replace(wire, delta, delta+`,"reasoning_content":"private"`, 1),
		"thought_tokens":     strings.Replace(wire, `"total_tokens":24`, `"total_tokens":24,"completion_tokens_details":{"reasoning_tokens":4}`, 1),
		"length":             strings.Replace(wire, `"stop"`, `"length"`, 1),
		"invalid_usage":      strings.Replace(wire, `"total_tokens":24`, `"total_tokens":5`, 1),
		"duplicate_terminal": first + wire,
		"malformed":          first + "data: {\n\n" + tail + done,
	} {
		t.Run(k, func(t *testing.T) {
			a := attempt{stream: true, raw: *bytes.NewBufferString(body)}
			if got := a.emptyAssistantTurn(); got != nil {
				t.Fatalf("accepted invalid response %+v", got)
			}
		})
	}
}
