package harness

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestDelegationPacketAndReport(t *testing.T) {
	var plain *Delegation
	if v, err := plain.Instruction("unchanged"); err != nil || v != "unchanged" {
		t.Fatal(v, err)
	}
	for _, d := range []Delegation{{}, {Goal: "foo", Constraints: []string{" "}}, {Goal: "foo", AcceptanceCriteria: make([]string, 13)}, {Goal: "foo", ArtifactRefs: []string{strings.Repeat("a", 1025)}}, {Goal: "foo", ArtifactRefs: []string{"x\x00y"}}} {
		if _, err := d.Instruction("base"); !errors.Is(err, ErrInvalidInput) {
			t.Fatal(d, err)
		}
	}
	d := Delegation{Goal: "read only", ArtifactRefs: []string{"local/path"}}
	if _, err := d.Instruction(strings.Repeat("a", 64<<10)); !errors.Is(err, ErrInvalidInput) {
		t.Fatal(err)
	}
	for _, tc := range []struct{ text, want string }{
		{`{"status":"completed","summary":"done","remainingIssues":[],"evidenceRefs":["file"]}`, "completed"},
		{`{"status":"completed","summary":"done","remainingIssues":["build skipped"],"evidenceRefs":[]}`, "partial"},
		{`{"status":"completed","summary":"done"}`, "partial"},
		{`{"status":"blocked","summary":"approval","remainingIssues":["not run"],"evidenceRefs":[]}`, "blocked"},
		{strings.Repeat("乱码", 6000), "partial"},
	} {
		out := FormatDelegationReport(tc.text)
		var r DelegationReport
		if json.Unmarshal([]byte(out), &r) != nil || !utf8.ValidString(out) || r.Status != tc.want || len(r.Summary) > 8195 {
			t.Fatal(r.Status)
		}
	}
}
