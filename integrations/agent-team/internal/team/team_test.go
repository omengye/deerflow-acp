package team

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// The shared context drops the oldest messages first so public state always
// fits, and fails only when goal, roster and state alone exceed the budget.
func TestSharedContextKeepsStateWithinBudget(t *testing.T) {
	tm := Team{ID: "t", Goal: "goal"}
	members := []Member{{ID: "a", Name: "A"}, {ID: "b", Name: "B"}}
	entries := []StateEntry{{ID: "e", Kind: "plan", Title: "Plan", Content: "keep me", Status: EntryActive}, {ID: "old", Status: EntryArchived, Content: "archived"}}
	var msgs []Message
	for i := 0; i < 10; i++ {
		msgs = append(msgs, Message{JobID: string(rune('0' + i)), Text: strings.Repeat("m", 5000)})
	}
	c, err := SharedContext(tm, members, entries, msgs)
	if err != nil {
		t.Fatal(err)
	}
	if JSONSize(c) > ContextBytes || len(c.Messages) == 0 || c.Messages[len(c.Messages)-1].JobID != "9" {
		t.Fatalf("size %d, %d messages", JSONSize(c), len(c.Messages))
	}
	if len(c.PublicState.Entries) != 1 || c.PublicState.Entries[0].ID != "e" {
		t.Fatalf("context state = %+v", c.PublicState.Entries)
	}
	tm.Goal = strings.Repeat("g", ContextBytes)
	if _, err = SharedContext(tm, members, entries, msgs); err == nil {
		t.Fatal("an oversized goal was accepted")
	}
}

// Truncated results never split a UTF-8 character.
func TestTruncateResultKeepsValidUTF8(t *testing.T) {
	answer := strings.Repeat("答", ResultBytes) // 3 bytes each
	text, cut := TruncateResult(answer)
	if !cut || !utf8.ValidString(text) || !strings.HasSuffix(text, "page by page.]") {
		t.Fatalf("cut=%v valid=%v", cut, utf8.ValidString(text))
	}
	if short, cut := TruncateResult("ok"); cut || short != "ok" {
		t.Fatalf("short answer changed: %q", short)
	}
}

// A request from a member who has since left is still attributed to that
// member, never presented as coming from the user.
func TestPromptAttributesRequestsFromFormerMembers(t *testing.T) {
	job := Job{ID: "j", MemberID: "a", SourceMemberID: "gone", Kind: KindRequest, Text: "do it"}
	p := Prompt(job, []Member{{ID: "a", Name: "A"}}, Context{})
	if !strings.Contains(p, `"member_id": "gone"`) || strings.Contains(p, `"requested_by": "user"`) {
		t.Fatalf("prompt = %s", p)
	}
}
