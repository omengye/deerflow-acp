package eino

import (
	"errors"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

func TestADKGoalTerminalEvidence(t *testing.T) {
	for _, tt := range []struct {
		name   string
		reason genai.FinishReason
		want   error
	}{
		{"limited", genai.FinishReasonMaxTokens, nil},
		{"blocked", genai.FinishReasonSafety, harness.ErrModelResponseInvalid},
		{"interrupted", genai.FinishReasonStop, harness.ErrExecutionConflict},
		{"failed", genai.FinishReasonStop, harness.ErrExecutionConflict},
		{"different_invocation", genai.FinishReasonStop, harness.ErrExecutionConflict},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			svc := session.InMemoryService()
			s, err := svc.Create(ctx, &session.CreateRequest{AppName: "app", UserID: "u", SessionID: "s"})
			if err != nil {
				t.Fatal(err)
			}
			ev := session.NewEvent(ctx, "run")
			ev.Author = "lead"
			ev.Content = genai.NewContentFromText("answer", genai.RoleModel)
			ev.FinishReason = tt.reason
			switch tt.name {
			case "interrupted":
				ev.Interrupted = true
			case "failed":
				ev.ErrorCode = "model_error"
			case "different_invocation":
				ev.InvocationID = "different"
			}
			if err = svc.AppendEvent(ctx, s.Session, ev); err != nil {
				t.Fatal(err)
			}
			_, evaluate, err := adkGoalEvidence(s.Session, "run", "answer", nil)
			if evaluate || !errors.Is(err, tt.want) {
				t.Fatalf("unexpected goal evaluation=%t err=%v", evaluate, err)
			}
		})
	}
}
