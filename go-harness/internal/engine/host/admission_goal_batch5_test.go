package host

import (
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

func TestADKGoalEvidenceIncludesUserResumedStructuredTools(t *testing.T) {
	ctx := t.Context()
	svc := session.InMemoryService()
	created, err := svc.Create(ctx, &session.CreateRequest{AppName: "a", UserID: "u", SessionID: "s"})
	if err != nil {
		t.Fatal(err)
	}

	// Resumed task_wait response authored by "user" with structured JSON payload.
	waitEv := session.NewEvent(ctx, "inv-1")
	waitEv.Author = "user"
	waitEv.Content = &genai.Content{
		Role: genai.RoleUser,
		Parts: []*genai.Part{{
			FunctionResponse: &genai.FunctionResponse{
				ID:   "call-wait",
				Name: "task_wait",
				Response: map[string]any{
					"id":     "bg-1",
					"status": "completed",
					"output": "verified-build-green",
				},
			},
		}},
	}
	if err := svc.AppendEvent(ctx, created.Session, waitEv); err != nil {
		t.Fatal(err)
	}

	// Structured host tool outside the original 6-tool switch (e.g. glob).
	globEv := session.NewEvent(ctx, "inv-1")
	globEv.Author = "lead"
	globEv.Content = &genai.Content{
		Role: genai.RoleUser,
		Parts: []*genai.Part{{
			FunctionResponse: &genai.FunctionResponse{
				ID:   "call-glob",
				Name: "glob",
				Response: map[string]any{
					"files": []any{"main.go"},
				},
			},
		}},
	}
	if err := svc.AppendEvent(ctx, created.Session, globEv); err != nil {
		t.Fatal(err)
	}

	finalEv := session.NewEvent(ctx, "inv-1")
	finalEv.Author = "lead"
	finalEv.FinishReason = genai.FinishReasonStop
	finalEv.Content = &genai.Content{
		Role:  genai.RoleModel,
		Parts: []*genai.Part{{Text: "All checks passed."}},
	}
	if err := svc.AppendEvent(ctx, created.Session, finalEv); err != nil {
		t.Fatal(err)
	}

	got, err := svc.Get(ctx, &session.GetRequest{AppName: "a", UserID: "u", SessionID: "s"})
	if err != nil {
		t.Fatal(err)
	}
	receipts := map[string]harness.ToolReceipt{
		"call-wait": {ToolCallID: "call-wait", ToolName: "task_wait", State: harness.ReceiptCompleted},
		"call-glob": {ToolCallID: "call-glob", ToolName: "glob", State: harness.ReceiptCompleted},
	}
	evidence, finished, err := adkGoalEvidence(got.Session, "inv-1", "All checks passed.", receipts)
	if err != nil || !finished {
		t.Fatalf("adkGoalEvidence finished=%t err=%v", finished, err)
	}
	if len(evidence) != 2 {
		t.Fatalf("expected 2 evidence entries, got %d: %+v", len(evidence), evidence)
	}
	if evidence[0].ToolName != "task_wait" || !strings.Contains(evidence[0].Content, "verified-build-green") {
		t.Fatalf("missing user-authored task_wait evidence: %+v", evidence[0])
	}
	if evidence[1].ToolName != "glob" || !strings.Contains(evidence[1].Content, "main.go") {
		t.Fatalf("missing structured glob evidence: %+v", evidence[1])
	}
}
