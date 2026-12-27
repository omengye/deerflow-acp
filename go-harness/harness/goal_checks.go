package harness

import (
	"fmt"
	"regexp"
	"strings"
)

type GoalCriterion struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}
type GoalCheck struct {
	ID       string   `json:"id"`
	Passed   *bool    `json:"passed"`
	Evidence []string `json:"evidence"`
}

var goalBullet = regexp.MustCompile(`^\s*(?:(?:[-*+]|\d{1,3}[.)])\s+|\d{1,3}、\s*)(?:\[[ xX]\]\s+)?(.+)$`)

// Only an explicit list in the user-set goal creates required checks. Never
// let a generated plan, tool result or quoted code add requirements.
func GoalCriteria(objective string) []GoalCriterion {
	var items []GoalCriterion
	var fence string
	for line := range strings.SplitSeq(objective, "\n") {
		line = strings.TrimSpace(line)
		if fence != "" {
			if strings.HasPrefix(line, fence) {
				fence = ""
			}
			continue
		}
		if strings.HasPrefix(line, "\x60\x60\x60") || strings.HasPrefix(line, "~~~") {
			fence = line[:3]
			continue
		}
		if m := goalBullet.FindStringSubmatch(line); m != nil {
			items = append(items, GoalCriterion{fmt.Sprintf("c%d", len(items)+1), strings.TrimSpace(m[1])})
		}
	}
	return items
}

// CanVerifyGoal excludes delegation reports and planning notes. A child can
// claim success without proving the effect to the parent.
func (r ToolReceipt) CanVerifyGoal() bool {
	if r.State != ReceiptCompleted || r.Error != "" || r.FailureCode != "" {
		return false
	}
	switch r.ToolName {
	case "", "task", "background_agent", "task_status", "task_wait", "task_cancel", "task_note", "write_todos":
		return false
	}
	return true
}

// RecoveredBy requires a separate, later call. Unknown effects cannot be
// resolved by merely finishing the turn. An explicit uncertain, permission,
// cancellation or quota error always stays a blocker.
func (r ToolReceipt) RecoveredBy(proof ToolReceipt) bool {
	if !r.AgentRecoverable || !proof.CanVerifyGoal() || r.ArgumentsDigest == "" || proof.ToolName != r.ToolName || proof.ArgumentsDigest != r.ArgumentsDigest {
		return false
	}
	switch r.FailureCode {
	case "permission", "uncertain", "cancelled", "quota":
		return false
	}
	switch r.State {
	case ReceiptFailed, ReceiptNotExecuted, ReceiptNoEffect:
		return r.UpdatedAt.IsZero() || !proof.CreatedAt.Before(r.UpdatedAt)
	case ReceiptUncertain:
		return !r.UpdatedAt.IsZero() && proof.CreatedAt.After(r.UpdatedAt)
	}
	return false
}

// GoalRecoveryVerified checks the full durable run even when an older failure
// has left the context. Uncertain effects require a cited, subsequent proof;
// they cannot authorize another automated iteration or rewrite the receipt.
func GoalRecoveryVerified(receipts map[string]ToolReceipt, v GoalEvaluation) bool {
	refs := make(map[string]bool)
	collect := func(ids []string) {
		for _, id := range ids {
			if id != "answer" {
				refs[strings.TrimPrefix(id, "tool:")] = true
			}
		}
	}
	collect(v.Evidence)
	for _, check := range v.Checks {
		if check.Passed != nil && *check.Passed {
			collect(check.Evidence)
		}
	}
	latest := make(map[[2]string]ToolReceipt)
	cited := make(map[[2]string]ToolReceipt)
	for id, r := range receipts {
		if !r.CanVerifyGoal() {
			continue
		}
		key := [2]string{r.ToolName, r.ArgumentsDigest}
		if old, ok := latest[key]; !ok || old.CreatedAt.Before(r.CreatedAt) {
			latest[key] = r
		}
		if refs[id] {
			if old, ok := cited[key]; !ok || old.CreatedAt.Before(r.CreatedAt) {
				cited[key] = r
			}
		}
	}
	for _, r := range receipts {
		if r.State == ReceiptCompleted && r.Error == "" && r.FailureCode == "" {
			continue
		}
		key := [2]string{r.ToolName, r.ArgumentsDigest}
		proof := latest[key]
		if r.State == ReceiptUncertain {
			if v.Status != "achieved" {
				return false
			}
			proof = cited[key]
		}
		if !r.RecoveredBy(proof) {
			return false
		}
	}
	return true
}

// Match the original numbered criteria exactly once. The trusted caller
// supplies only completed receipts in the same run. Model-written IDs,
// assistant promises and child self-reports cannot manufacture verification.
func ValidGoalChecks(criteria []GoalCriterion, v GoalEvaluation, completed func(string) bool) bool {
	if len(criteria) == 0 {
		return len(v.Checks) == 0
	}
	if len(criteria) > MaxAcceptanceCriteria || len(v.Checks) != len(criteria) {
		return false
	}
	pending := make(map[string]bool, len(criteria))
	for _, item := range criteria {
		pending[item.ID] = true
	}
	all := true
	for _, check := range v.Checks {
		if !pending[check.ID] || check.Passed == nil || len(check.Evidence) > 4 {
			return false
		}
		delete(pending, check.ID)
		if !*check.Passed {
			all = false
		} else if len(check.Evidence) == 0 {
			return false
		}
		for _, ref := range check.Evidence {
			id, ok := strings.CutPrefix(ref, "tool:")
			if !ok || id == "" || len(id) > 512 || completed == nil || !completed(id) {
				return false
			}
		}
	}
	return (v.Status != "achieved" || all) && (v.Status != "goal_not_met_yet" || !all)
}
