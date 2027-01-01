package guard

import (
	"testing"
	"time"

	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

func TestCompactionRetryKeepsOriginalPromptAndSteering(t *testing.T) {
	ctx := t.Context()
	svc := session.InMemoryService()
	state, err := svc.Create(ctx, &session.CreateRequest{AppName: "app", UserID: "u", SessionID: "s"})
	if err != nil {
		t.Fatal(err)
	}
	g := &Guard{native: state.Session, promptInvocation: "turn"}
	appendEvent := func(invocation, author, text string) {
		t.Helper()
		e := session.NewEvent(ctx, invocation)
		e.Author = author
		e.Content = genai.NewContentFromText(text, genai.Role(author))
		e.Timestamp = time.Unix(1700000000+int64(g.native.Events().Len()), 0)
		if err := svc.AppendEvent(ctx, g.native, e); err != nil {
			t.Fatal(err)
		}
	}
	appendEvent("prior", "user", "earlier prompt")
	if g.PromptTailSize() != 0 {
		t.Fatal("missing current input admitted")
	}
	appendEvent("turn", "user", "original prompt")
	appendEvent("turn", "user", "new guidance")
	appendEvent("turn", "user", "more detail")
	if got := g.PromptTailSize(); got != 3 {
		t.Fatalf("protected %d events, want original prompt and both updates", got)
	}
	appendEvent("turn", "model", "partial answer")
	if g.PromptTailSize() != 0 {
		t.Fatal("replay after output admitted")
	}
}
