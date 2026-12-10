package team

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// The shared context carries the goal, roster and brief, and fails when they
// exceed its budget.
func TestSharedContextStaysWithinBudget(t *testing.T) {
	tm := Team{ID: "t", Goal: "goal"}
	members := []Member{{ID: "a", Name: "A"}, {ID: "b", Name: "B"}}
	brief := &ReviewBrief{Criteria: "cite sources"}
	c, err := SharedContext(tm, members, brief)
	if err != nil {
		t.Fatal(err)
	}
	if c.Goal != "goal" || len(c.Members) != 2 || c.Brief != brief {
		t.Fatalf("context = %+v", c)
	}
	tm.Goal = strings.Repeat("g", ContextBytes)
	if _, err = SharedContext(tm, members, nil); err == nil {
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
