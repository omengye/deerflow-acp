package guard

import (
	"time"

	"google.golang.org/genai"
)

// PromptTailSize returns zero unless the saved turn contains only the
// original user input and follow-ups. A nil-input retry must never resume
// through an unidentified turn or a tool call.
func (g *Guard) PromptTailSize() int {
	g.modelMu.Lock()
	defer g.modelMu.Unlock()
	return g.promptTail().count
}

type promptTail struct {
	count int
	start time.Time
}

func (g *Guard) promptTail() promptTail {
	var tail promptTail
	if g.native == nil || g.promptInvocation == "" {
		return tail
	}
	for ev := range g.native.Events().All() {
		if ev == nil || ev.Actions.Compaction != nil {
			continue
		}
		if tail.count == 0 && ev.InvocationID != g.promptInvocation {
			continue
		}
		if ev.InvocationID != g.promptInvocation || ev.Author != "user" || ev.Branch != "" || ev.IsolationScope != "" ||
			ev.Content == nil || ev.Content.Role != genai.RoleUser || len(ev.Content.Parts) == 0 || ev.Partial {
			return promptTail{}
		}
		for _, part := range ev.Content.Parts {
			if part == nil || part.FunctionResponse != nil || part.FunctionCall != nil {
				return promptTail{}
			}
		}
		if tail.count == 0 || ev.Timestamp.Before(tail.start) {
			tail.start = ev.Timestamp
		}
		tail.count++
	}
	return tail
}
