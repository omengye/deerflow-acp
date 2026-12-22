package store_test

import (
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/store"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

func TestWaveReferencesAndLeadIsolation(t *testing.T) {
	s, tm, ms := open(t)
	ctx := t.Context()
	lead := "lead"
	if _, e := s.PatchMember(ctx, tm.ID, ms[1].ID, 1, store.MemberPatch{Seat: &lead}); e != nil {
		t.Fatal(e)
	}
	in := store.CollaborationRequest{Body: "review", MemberIDs: []string{ms[0].ID, ms[1].ID}, ExpectedTeamRevision: 2}
	thread, err := s.Collaborate(ctx, tm.ID, "", "r", in, testGrant)
	if err != nil {
		t.Fatal(err)
	}
	plan := pendingJob(t, s)
	if plan.MemberID != ms[1].ID {
		t.Fatal("lead election ignored")
	}
	if _, err = s.RemoveMember(ctx, tm.ID, "A"); err == nil {
		t.Fatal("member removed during private dispatch")
	}
	reply(t, s, plan.ID, `{"action":"dispatch","assignments":[{"member":"A","task":"long reply"}]}`)
	first := pendingJob(t, s)
	full := strings.Repeat("证据\\\"\n", 8000)
	reply(t, s, first.ID, full)
	second := pendingJob(t, s)
	reply(t, s, second.ID, `{"action":"dispatch","assignments":[{"member":"B","task":"examine"}]}`)
	review := pendingJob(t, s)
	shared := planContext(t, s, review.Root)
	if len(shared.Previous) != 1 || shared.Previous[0].TotalBytes != len(full) || !shared.Previous[0].Truncated || shared.Previous[0].ResultJobID != first.ID || team.JSONSize(shared) > team.ContextBytes {
		t.Fatalf("context size %d", team.JSONSize(shared))
	}
	for _, id := range []string{plan.ID, second.ID, review.ID} {
		if ok, e := s.ScopedResult(ctx, review.ID, id); e != nil || ok {
			t.Fatal("revealed private or same-wave result", id, e)
		}
	}
	if ok, e := s.ScopedResult(ctx, review.ID, first.ID); e != nil || !ok {
		t.Fatal("legitimate result hidden", e)
	}
	value, e := s.Output(ctx, first.ID)
	if e != nil || value != full {
		t.Fatal("lost long output")
	}
	if _, _, e = s.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: "A", SourceMemberID: review.MemberID, SourceScope: review.ID, Text: "take over", RequestKey: "outside"}); e == nil {
		t.Fatal("bypassed coordinator")
	}
	reply(t, s, review.ID, "reviewed")
	reply(t, s, pendingJob(t, s).ID, `{"action":"complete"}`)
	turns, e := s.Timeline(ctx, thread)
	if e != nil || len(turns) != 1 || len(turns[0].Steps) != 2 || turns[0].LeadID != ms[1].ID || turns[0].Status != "completed" {
		t.Fatal("timeline", e)
	}
}
