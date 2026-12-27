package harness

import (
	"strings"
	"testing"
	"time"
)

func TestRecoveryNeedsLaterCitedProof(t *testing.T) {
	now := time.Now()
	r := ToolReceipt{ToolName: "execute", ArgumentsDigest: "x", State: ReceiptUncertain, AgentRecoverable: true, UpdatedAt: now}
	proof := ToolReceipt{ToolName: "execute", ArgumentsDigest: "x", State: ReceiptCompleted, CreatedAt: now.Add(time.Second)}
	m := map[string]ToolReceipt{"original": r, "check": proof}
	v := GoalEvaluation{Status: "achieved", Evidence: []string{"tool:check"}}
	if !GoalRecoveryVerified(m, v) {
		t.Fatal("verified repair rejected")
	}
	for i := 0; i < 7; i++ {
		a, b, verdict := r, proof, v
		switch i {
		case 0:
			verdict.Evidence = []string{"answer"}
		case 1:
			verdict.Status = "goal_not_met_yet"
		case 2:
			b.CreatedAt = now.Add(-time.Second)
		case 3:
			b.ArgumentsDigest = "other"
		case 4:
			a.FailureCode = "uncertain"
		case 5:
			a.FailureCode = "permission"
		case 6:
			a.AgentRecoverable = false
		}
		m["original"], m["check"] = a, b
		if GoalRecoveryVerified(m, verdict) {
			t.Fatal(i)
		}
	}
}

func TestGoalCriteriaAndReceiptChecks(t *testing.T) {
	if GoalCriteria("write an article") != nil || GoalCriteria("") != nil {
		t.Fatal("manufactured criteria")
	}
	items := GoalCriteria("验收\n1、检查文件\n~~~sh\n- hidden\n~~~\n* [ ] 运行测试\n> - 引用")
	if len(items) != 2 || items[0].ID != "c1" || items[0].Text != "检查文件" || items[1].Text != "运行测试" {
		t.Fatal(items)
	}
	yes, no := true, false
	a := GoalCheck{"c1", &yes, []string{"tool:a"}}
	b := GoalCheck{"c2", &yes, []string{"tool:b"}}
	ok := func(id string) bool { return id == "a" || id == "b" }
	for _, tt := range []struct {
		status string
		checks []GoalCheck
		want   bool
	}{
		{"achieved", []GoalCheck{b, a}, true},
		{"achieved", []GoalCheck{a, a}, false},
		{"achieved", []GoalCheck{a}, false},
		{"achieved", []GoalCheck{a, {"c2", &no, nil}}, false},
		{"achieved", []GoalCheck{a, {"c2", nil, b.Evidence}}, false},
		{"achieved", []GoalCheck{a, {"c2", &yes, nil}}, false},
		{"achieved", []GoalCheck{a, {"c2", &yes, []string{"answer"}}}, false},
		{"achieved", []GoalCheck{a, {"c2", &yes, []string{"tool:other"}}}, false},
		{"achieved", []GoalCheck{a, {"c3", &yes, b.Evidence}}, false},
		{"goal_not_met_yet", []GoalCheck{a, b}, false},
		{"goal_not_met_yet", []GoalCheck{a, {"c2", &no, nil}}, true},
	} {
		if ValidGoalChecks(items, GoalEvaluation{Status: tt.status, Checks: tt.checks}, ok) != tt.want {
			t.Fatal(tt)
		}
	}
	if ValidGoalChecks(GoalCriteria(strings.Repeat("- read\n", 13)), GoalEvaluation{}, ok) {
		t.Fatal("excessive checks")
	}
	for _, name := range []string{"task", "task_wait", "task_status", "background_agent", "task_note", "write_todos", ""} {
		if (ToolReceipt{State: ReceiptCompleted, ToolName: name}).CanVerifyGoal() {
			t.Fatal(name)
		}
	}
}
