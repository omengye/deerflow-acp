package guard

import (
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"google.golang.org/genai"
)

// HasCompactableHistory reports whether prior events exist before the current
// prompt invocation that ADK compaction can summarize.
func (g *Guard) hasCompactableHistoryLocked() bool {
	tail := g.promptTail()
	if g.native == nil || tail.count == 0 {
		return false
	}
	for ev := range g.native.Events().All() {
		if ev == nil || ev.Partial || ev.Actions.Compaction != nil || ev.Content == nil || len(ev.Content.Parts) == 0 {
			continue
		}
		if ev.InvocationID != g.promptInvocation && ev.Timestamp.Before(tail.start) {
			return true
		}
	}
	return false
}

// ConsumeLocalContextOverflow atomically consumes a single retryable local
// context-window rejection when compactable history exists, clearing only that
// exact ErrContextLimit failure so compactRejectedPrompt can run one retry.
func (g *Guard) ConsumeLocalContextOverflow() bool {
	g.modelMu.Lock()
	defer g.modelMu.Unlock()
	if !g.localOverflow || !g.hasCompactableHistoryLocked() {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.err != harness.ErrContextLimit {
		return false
	}
	g.localOverflow = false
	g.err = nil
	return true
}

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
