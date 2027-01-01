package googleadk

import (
	"encoding/json"
	"testing"

	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

func TestStoppedCallsOnlyRepairUnansweredHistory(t *testing.T) {
	call := func(id string) *genai.Part {
		return &genai.Part{FunctionCall: &genai.FunctionCall{ID: id, Name: "work"}}
	}
	batch := &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{call("a"), call("b"), call("c")}}
	done := &genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{ID: "b", Name: "work", Response: map[string]any{"result": "completed"}}}}}
	used := genai.NewContentFromText("Earlier request", genai.RoleUser)
	now := genai.NewContentFromText("Current request", genai.RoleUser)
	live := &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{call("live")}}
	history := []*genai.Content{used, batch, done, now, live}
	before, _ := json.Marshal(history)
	req := &model.LLMRequest{Contents: history}
	for range 2 {
		if _, err := closeStoppedCalls(nil, req); err != nil {
			t.Fatal(err)
		}
		if len(req.Contents) != 7 || req.Contents[0] != used || req.Contents[1] != batch || req.Contents[4] != done || req.Contents[5] != now || req.Contents[6] != live {
			t.Fatalf("existing messages changed or an answer was duplicated: %+v", req.Contents)
		}
		for i, id := range []string{"a", "c"} {
			r := req.Contents[i+2].Parts[0].FunctionResponse
			if r == nil || r.ID != id || r.Name != "work" || len(r.Response) != 1 || r.Response["error"] == nil {
				t.Fatalf("unsafe interrupted result: %+v", r)
			}
		}
	}
	if after, _ := json.Marshal(history); string(before) != string(after) {
		t.Fatal("durable history was mutated")
	}
}
