package tools

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/hosttool"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
)

func TestAskUserQuestionToolUsesHostIdentityAndReturnsAnswers(t *testing.T) {
	item, err := AskUserQuestionTool(harness.RunRequest{Session: harness.Session{ID: "session"}, RunID: "run"}, func(_ context.Context, request harness.UserInputRequest) (harness.UserInputResponse, error) {
		if request.SessionID != "session" || request.RunID != "run" || request.ToolCallID != "question-call" || len(request.Questions) != 2 || request.Questions[0].ID != "q1" || request.Questions[1].ID != "q2" || request.Questions[0].Header != "环境" {
			t.Fatalf("lost host identity or question data: %+v", request)
		}
		return harness.UserInputResponse{Outcome: "accepted", Answers: []harness.UserInputAnswer{{QuestionID: "q1", Answers: []string{"测试"}}, {QuestionID: "q2", Answers: []string{"用户填写的文本"}}}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	output, err := item.(hosttool.TextTool).Run(interaction.WithToolCallID(context.Background(), "question-call"), `{"questions":[{"header":"环境","question":"部署到哪里？","options":[{"label":"测试"},{"label":"生产"}]},{"question":"备注是什么？"}]}`)
	if err != nil || output == "" {
		t.Fatalf("tool exchange failed: %+v %v", output, err)
	}
	var response harness.UserInputResponse
	if err = json.Unmarshal([]byte(output), &response); err != nil || response.Outcome != "accepted" || response.Answers[1].Answers[0] != "用户填写的文本" {
		t.Fatalf("answer lost: %+v %v", output, err)
	}
}

func TestAskUserQuestionRejectsInvalidArgumentsBeforeClient(t *testing.T) {
	called := false
	item, err := AskUserQuestionTool(harness.RunRequest{Session: harness.Session{ID: "session"}, RunID: "run"}, func(context.Context, harness.UserInputRequest) (harness.UserInputResponse, error) {
		called = true
		return harness.UserInputResponse{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{`null`, `{}`, `{"questions":[]}`, `{"questions":[{"id":"forged","question":"q"}]}`, `{"sessionId":"foreign","questions":[{"question":"q"}]}`, `{"questions":[{"question":"q"}]} {}`} {
		_, err = item.(hosttool.TextTool).Run(context.Background(), raw)
		var rejected *harness.ToolNotExecutedError
		if !errors.As(err, &rejected) || called {
			t.Fatalf("invalid request reached client: %s %v", raw, err)
		}
	}
	if _, err = decodeUserQuestions(`{"questions":[{"question":"q","options":[{"label":"same"},{"label":"same"}]}]}`, "session", "run", "call"); err == nil {
		t.Fatal("duplicate choices accepted")
	}
}
