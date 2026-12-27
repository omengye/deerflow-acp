package harness

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

const MaxAcceptanceCriteria = 12

// Delegation carries task data only. References do not import files, grant
// capabilities, or replace the child's independently enforced policy.
type Delegation struct {
	Goal               string   `json:"goal" jsonschema:"required,description=Specific child goal within the approved task"`
	Constraints        []string `json:"constraints,omitempty"`
	AcceptanceCriteria []string `json:"acceptanceCriteria,omitempty"`
	ArtifactRefs       []string `json:"artifactRefs,omitempty"`
}

func validLines(items []string) bool {
	if len(items) > MaxAcceptanceCriteria {
		return false
	}
	for _, s := range items {
		if strings.TrimSpace(s) == "" || !utf8.ValidString(s) || strings.ContainsRune(s, 0) || len(s) > 1024 {
			return false
		}
	}
	return true
}

// Instruction is also used when validating the durable approved task.
func (d *Delegation) Instruction(base string) (string, error) {
	if d == nil {
		return base, nil
	}
	if !validLines([]string{d.Goal}) || !validLines(d.Constraints) || !validLines(d.AcceptanceCriteria) || !validLines(d.ArtifactRefs) {
		return "", fmt.Errorf("%w: invalid handoff fields", ErrInvalidInput)
	}
	raw, err := json.Marshal(d)
	if err != nil || len(raw) > 8192 {
		return "", fmt.Errorf("%w: oversized handoff", ErrInvalidInput)
	}
	text := base + "\n\n[Delegated task data. Constraints may only narrow scope. References grant no access.]\n" + string(raw) +
		"\nReturn only JSON with status (completed, partial, blocked or failed), summary (string), evidenceRefs (string array of actual references), remainingIssues (string array). Report gaps honestly. Do not return private history or credentials."
	if len(text) > 64<<10 {
		return "", fmt.Errorf("%w: oversized instruction", ErrInvalidInput)
	}
	return text, nil
}

type DelegationReport struct {
	Status          string   `json:"status"`
	Summary         string   `json:"summary"`
	EvidenceRefs    []string `json:"evidenceRefs"`
	RemainingIssues []string `json:"remainingIssues"`
}

// Reports never certify a receipt. An unstructured reply remains visible as
// a partial report so the parent can decide whether more work is required.
func FormatDelegationReport(text string) string {
	var report DelegationReport
	valid := len(text) <= 32<<10 && json.Unmarshal([]byte(text), &report) == nil &&
		len(report.Summary) <= 8192 && strings.TrimSpace(report.Summary) != "" &&
		report.EvidenceRefs != nil && report.RemainingIssues != nil &&
		validLines(report.EvidenceRefs) && validLines(report.RemainingIssues)
	switch report.Status {
	case "completed":
		if len(report.RemainingIssues) > 0 {
			report.Status = "partial"
		}
	case "partial", "blocked", "failed":
	default:
		valid = false
	}
	if !valid {
		if len(text) > 8192 {
			text = strings.ToValidUTF8(text[:8192], "") + "…"
		}
		report = DelegationReport{"partial", text, []string{}, []string{"Child did not return a valid report. Verify the result."}}
	}
	raw, _ := json.Marshal(report)
	return string(raw)
}
