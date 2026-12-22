package team

import (
	"os"
	"strings"
	"testing"
)

func TestPhase1Contract(t *testing.T) {
	f, err := os.Open("testdata/phase1.json")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var v struct {
		Nodes   []WorkspaceIdentity
		Grants  []Grant
		Verdict Verdict
	}
	if err = DecodeRequest(f, &v); err != nil {
		t.Fatal(err)
	}
	t.Run("A09", func(t *testing.T) {
		for _, x := range []struct {
			i, j   int
			blocks bool
		}{{0, 0, true}, {0, 1, true}, {0, 2, false}, {3, 4, true}, {0, 3, true}} {
			a, b := v.Nodes[x.i], v.Nodes[x.j]
			if a.Conflicts(b) != x.blocks || b.Conflicts(a) != x.blocks {
				t.Errorf("%v", x)
			}
		}
	})
	t.Run("A03_A07_A10", func(t *testing.T) {
		for _, g := range v.Grants {
			if err := g.Validate(g.MemberID == "review", true); err != nil {
				t.Fatal(err)
			}
		}
		a := v.Grants[0]
		if !a.ContainsPath("docs/report.md") || !a.ContainsPath("src/file") || a.ContainsPath("src2/x") || a.ContainsPath("src/../secret") {
			t.Fatal("path boundary")
		}
		if Ceiling("", "allow_always") != "ask" || Ceiling("allow_always", "deny", "ask") != "deny" || Ceiling("bogus") != "deny" {
			t.Fatal("ceiling")
		}
		b := Grant{MemberID: a.MemberID, ReadWorkspace: v.Grants[1].ReadWorkspace, WriteFiles: []string{"src/main.go"}}
		if !b.SubsetOf(a) || a.SubsetOf(b) || b.Validate(true, true) == nil {
			t.Fatal("grant escalation")
		}
		b.ExtraTools = []string{"str_replace"}
		if b.Validate(false, false) == nil {
			t.Fatal("reserved tool")
		}
	})
	t.Run("G03", func(t *testing.T) {
		x := v.Verdict
		if x.Validate("review", "r1", x.Evidence) != nil || x.Validate("work", "r1", x.Evidence) == nil || x.Validate("review", "r2", x.Evidence) == nil || x.Validate("fact_check", "r1", nil) == nil {
			t.Fatal("review boundary")
		}
	})
	for _, bad := range []string{`{"memberId":"a","MemberID":"b"}`, `{"unknown":1}`, `{}{}`, `null`, strings.Repeat(" ", 1<<20) + "{}"} {
		if DecodeRequest(strings.NewReader(bad), new(Grant)) == nil {
			t.Error("unexpected request accepted")
		}
	}
}
