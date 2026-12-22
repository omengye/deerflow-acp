package store

import (
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInheritedWorkToolsAcrossPolicies(t *testing.T) {
	for policy, slots := range map[string][]string{
		"implementation_review": {"product-manager", "developer", "reviewer"},
		"two_sides":             {"proponent", "critic"},
		"research_check":        {"researcher", "writer", "fact_checker"},
		"free":                  {"reviewer"},
	} {
		t.Run(policy, func(t *testing.T) {
			r := planRun{CompletionPolicy: policy, Input: RunInput{Policy: policy}}
			for _, slot := range slots {
				m := team.Member{ID: slot, Slot: slot, Seat: "worker", Permission: "allow_always"}
				if slot == "reviewer" || slot == "fact_checker" {
					m.Seat = "reviewer"
				}
				g := team.Grant{MemberID: slot, WebTools: []string{"web_search"}}
				if !ReviewOnly(m, StepPurpose(policy, m)) {
					g.WriteDirectories = []string{"."}
					g.ExtraTools = []string{"bash", "execute", "skill"}
				}
				r.Members = append(r.Members, m)
				r.Input.MemberIDs = append(r.Input.MemberIDs, m.ID)
				r.Input.Grants = append(r.Input.Grants, g)
			}
			if err := r.validatePolicy(); err != nil {
				t.Fatal(err)
			}
			switch policy {
			case "implementation_review":
				r.Input.Grants[1].WriteDirectories = nil
				if r.checkDelivery(r.Members[1], "files") == nil || r.checkDelivery(r.Members[1], "") == nil {
					t.Fatal("command alone satisfies delivery")
				}
				if err := r.checkDelivery(r.Members[1], "text"); err != nil {
					t.Fatal(err)
				}
			case "research_check":
				r.Input.Grants[0].WebTools = nil
				if r.validatePolicy() == nil {
					t.Fatal("offline research accepted")
				}
			case "free":
				if !r.Input.Grants[0].EditsFiles() {
					t.Fatal("ordinary architect work was restricted")
				}
			}
		})
	}
}

func TestVerdictReworkAndVersionChecks(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "report")
	write := func(text string) {
		if err := os.WriteFile(file, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("v1")
	step := func(purpose, member, root, rev string, wave int) planStep {
		return planStep{Purpose: purpose, StepSpec: StepSpec{MemberID: member}, Wave: wave, Status: team.StatusCompleted, Root: root, Artifact: rev, Evidence: Evidence{ResultID: root}}
	}
	a := step("deliverable", "dev", "j1", "artifact1", 1)
	a.Evidence.Files = map[string]string{"report": fileVersion(dir, "report")}
	a.Evidence.Workspace = dir
	a.Evidence.Written = true
	v := team.Verdict{Verdict: "pass", Revision: a.Artifact, Summary: "verified", Evidence: []string{"j1"}}
	b := step("review", "reviewer", "j2", a.Artifact, 2)
	b.Evidence.Verdict = &v
	r := planRun{CompletionPolicy: "implementation_review", Steps: []planStep{a, b}}
	assert := func(pass bool) {
		t.Helper()
		r.missingEvidence()
		if (len(r.Missing) == 0) != pass {
			t.Fatalf("want %v, missing %v", pass, r.Missing)
		}
	}
	assert(true)
	j := team.Job{ID: b.Root, MemberID: b.MemberID}
	if checkVerdict(r, j, v) != nil {
		t.Fatal("legitimate verdict denied")
	}
	j.MemberID = a.MemberID
	if checkVerdict(r, j, v) == nil {
		t.Fatal("self review accepted")
	}
	v.Verdict = "changes_requested"
	assert(false)
	v.Verdict = "pass"
	write("external edit")
	assert(false)
	write("v2")
	next := step("deliverable", "dev", "j3", "artifact2", 3)
	next.Evidence.Files = map[string]string{"report": fileVersion(dir, "report")}
	next.Evidence.Workspace = dir
	next.Evidence.Written = true
	r.Steps = append(r.Steps, next)
	assert(false)
	last := step("review", "reviewer", "j4", next.Artifact, 4)
	r.Steps = append(r.Steps, last)
	if checkVerdict(r, team.Job{ID: last.Root, MemberID: last.MemberID}, v) == nil {
		t.Fatal("obsolete verdict")
	}
	v2 := team.Verdict{Revision: next.Artifact, Verdict: "pass", Evidence: []string{"j3"}, Summary: "verified again"}
	r.Steps[3].Evidence.Verdict = &v2
	assert(true)
	write("changed before completion")
	assert(false)
}
func TestCrossNodeProofRequiresAuthorizedResultAndExactBytes(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "report.md"), []byte("新数据\n"), 0600); err != nil {
		t.Fatal(err)
	}
	hash := fileVersion(dir, "report.md")
	e := Evidence{ResultID: "job", Files: map[string]string{"report.md": hash}}
	v := team.Verdict{Evidence: []string{"job", "report.md@" + hash}}
	if sharedFiles(e, "read report.md", v) || sharedFiles(e, "旧数据\n", v) {
		t.Fatal("path or stale content used for review")
	}
	if !sharedFiles(e, "新数据\n", v) || !sharedFiles(e, "public\n```file:report.md\n新数据\n\n```", v) {
		t.Fatal("denied verifiable public content")
	}
	v.Evidence = v.Evidence[:1]
	if sharedFiles(e, "新数据\n", v) {
		t.Fatal("missing file reference accepted")
	}
}

func TestReviewQuorumAndResearch(t *testing.T) {
	step := func(member, purpose string, wave int) planStep {
		return planStep{StepSpec: StepSpec{MemberID: member}, Purpose: purpose, Wave: wave, Status: team.StatusCompleted, Evidence: Evidence{ResultID: member}}
	}
	r := planRun{CompletionPolicy: "two_sides", Steps: []planStep{step("p", "pro", 1)}}
	r.missingEvidence()
	if len(r.Missing) == 0 {
		t.Fatal("absent critic")
	}
	r.Steps = append(r.Steps, step("c", "con", 1))
	r.missingEvidence()
	if len(r.Missing) > 0 {
		t.Fatal(r.Missing)
	}
	src := "https://research.example/source"
	r = planRun{CompletionPolicy: "research_check", Steps: []planStep{step("r", "research", 1), step("w", "draft", 2), step("f", "fact_check", 3)}}
	r.Steps[1].Artifact = "draft1"
	r.Steps[2].Artifact = "draft1"
	r.Steps[2].Evidence.Verdict = &team.Verdict{Revision: "draft1", Verdict: "pass", Summary: "checked", Evidence: []string{src}}
	r.Steps[0].Evidence.Sources = []string{src}
	r.Steps[1].Evidence.Sources = []string{src}
	r.missingEvidence()
	if len(r.Missing) == 0 {
		t.Fatal("missing real search")
	}
	r.Steps[0].Evidence.Network = true
	r.missingEvidence()
	if len(r.Missing) > 0 {
		t.Fatal(r.Missing)
	}
	r.Steps[0].Wave = 3
	r.missingEvidence()
	if len(r.Missing) == 0 {
		t.Fatal("new research invalidates draft")
	}
}
func TestStrictSchedulingActions(t *testing.T) {
	for _, invalid := range []string{`{"action":"ask","action":"complete"}`, `{"action":"dispatch","assignments":[{"member":"x","task":"go","profile":"bad"}]}`, "~~~json\n{}\n~~~", strings.Repeat("{}", 2)} {
		if _, err := decodeDecision(invalid); err == nil {
			t.Fatal("accepted", invalid)
		}
	}
}
