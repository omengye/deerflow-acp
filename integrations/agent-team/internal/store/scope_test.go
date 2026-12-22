package store_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/acp"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/store"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

func TestRoleSnapshotCASAndLeaseAcrossCoordinators(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "agent.db")
	openStore := func() *store.Store {
		st, e := store.Open(path)
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(func() { st.Close() })
		return st
	}
	s, other := openStore(), openStore()
	roster := []store.NewMember{{Name: "Boss", Profile: "p", Seat: "lead"}, {Name: "Dev", Profile: "q", Role: "engineer"}}
	submit := func(key string) team.Job {
		tm, e := s.CreateTeam(ctx, key, key, "goal", roster)
		if e != nil {
			t.Fatal(e)
		}
		ms, _ := s.Members(ctx, tm.ID)
		g := team.Grant{MemberID: ms[1].ID, WriteFiles: []string{"src/report"}}
		j, _, e := s.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: "Dev", RequestKey: key, Text: "edit", Access: "review", Input: store.RunInput{MemberIDs: []string{ms[1].ID}, Grants: []team.Grant{g}, ExpectedTeamRevision: 1}})
		if e != nil {
			t.Fatal(e)
		}
		return j
	}
	a, b, c := submit("a"), submit("b"), submit("c")
	lead, clear := "lead", ""
	if _, err := s.PatchMember(ctx, a.TeamID, a.MemberID, 1, store.MemberPatch{Seat: &lead, Role: &clear, ReplaceLead: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := other.PatchMember(ctx, a.TeamID, a.MemberID, 1, store.MemberPatch{Seat: &lead}); !errors.Is(err, team.ErrInvalid) {
		t.Fatal("stale update accepted")
	}
	ms, _ := s.Members(ctx, a.TeamID)
	if ms[0].Seat != "worker" || ms[1].Seat != "lead" || ms[1].Role != "" {
		t.Fatal(ms)
	}
	sc, err := other.Scope(ctx, a.ScopeID)
	if err != nil || sc.Member.Role != "engineer" || sc.Member.Seat != "worker" {
		t.Fatalf("snapshot changed: %+v", sc.Member)
	}
	if _, err = s.RemoveMember(ctx, a.TeamID, a.MemberID); err == nil {
		t.Fatal("removed active member")
	}
	freeze := func(st *store.Store, j team.Job, root string) error {
		b := acp.Binding{Scope: j.ID, SessionID: "s" + j.ID, ID: "b" + j.ID, Valid: true, Version: 2, Resource: "resource", Digest: "digest"}
		b.Effective = acp.Effective{ExecutionKind: "work", NodeID: j.TeamID, WorkspaceKey: j.TeamID}
		_, e := st.FreezeManaged(ctx, j.ID, "input", "connection", b, team.WorkspaceIdentity{NodeID: j.TeamID, Key: j.TeamID, LocalRoot: root})
		return e
	}
	if err = freeze(s, a, "/project"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Block(ctx, a.ID, "reconcile"); err != nil {
		t.Fatal(err)
	}
	if err = freeze(other, b, "/project/src"); !errors.Is(err, store.ErrBusyWorkspace) {
		t.Fatalf("lease: %v", err)
	}
	if err = freeze(other, c, "/project-sibling"); err != nil {
		t.Fatal(err)
	}
	if err = freeze(openStore(), b, "/project/src"); !errors.Is(err, store.ErrBusyWorkspace) {
		t.Fatal("lost lease across reopen")
	}
	if _, err = s.Finish(ctx, a.ID, team.StatusCancelled, "", "settled"); err != nil {
		t.Fatal(err)
	}
	if err = freeze(other, b, "/project/src"); err != nil {
		t.Fatal(err)
	}
}

func TestAtomicRevocationAndIdentity(t *testing.T) {
	s, tm, ms := open(t)
	ctx := t.Context()
	g := team.Grant{MemberID: ms[0].ID, WriteFiles: []string{"report"}}
	j, _, e := s.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: "A", RequestKey: "job", Text: "write", Access: "review", Input: store.RunInput{MemberIDs: []string{g.MemberID}, Grants: []team.Grant{g}}})
	if e != nil {
		t.Fatal(e)
	}
	if _, err := s.ObserveCeiling(ctx, j.ID, "ask"); err != nil {
		t.Fatal(err)
	}
	b := acp.Binding{Scope: j.ID, SessionID: "s", ID: "b", Valid: true, Version: 2, Resource: "resource", Digest: "digest"}
	b.Effective = acp.Effective{ExecutionKind: "work", NodeID: "node", WorkspaceKey: "k"}
	if _, e = s.FreezeManaged(ctx, j.ID, "input", "connection", b, team.WorkspaceIdentity{NodeID: "node", Key: "k"}); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Admitted(ctx, j.ID, "run/user", "run"); e != nil {
		t.Fatal(e)
	}
	req := &acp.PermissionRequest{SessionID: "s", Options: []acp.PermissionOption{{Kind: "allow_once", OptionID: "yes"}, {Kind: "reject_once", OptionID: "no"}}}
	m := &req.Meta.DeerFlow
	m.BindingID = "b"
	m.ConfigVersion = 2
	m.ResourceIdentity = "resource"
	m.ToolCallID = "tool"
	m.ExecutionRunID = "run"
	m.ArgumentsDigest = "args"
	m.TrustedBuiltin = true
	m.ApprovalID = "read1"
	m.Operation = "read_file"
	if d, _, e := s.Authorize(ctx, j.ID, req, 0); d != "yes" || e != nil {
		t.Fatalf("read: %s %v", d, e)
	}
	m.ApprovalID = "write"
	m.Operation = "str_replace"
	m.NormalizedTarget = "report"
	m.ExpectedFileVersion = "v"
	_, v, e := s.Authorize(ctx, j.ID, req, 0)
	if e != nil || v == 0 {
		t.Fatal("expected human approval", e)
	}
	if sc, e := s.ObserveCeiling(ctx, j.ID, "allow_always"); e != nil || sc.Ceiling != "ask" {
		t.Fatal("elevated")
	}
	if _, e = s.Decide(ctx, j.ID, "yes", v); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Decide(ctx, j.ID, "yes", v); e == nil {
		t.Fatal("decision replay")
	}
	if task, err := s.Task(ctx, j.Root); err != nil || len(task.Waiting) != 0 || task.Unfinished == 0 {
		t.Fatalf("consumed approval shown to a second window: %v (%d waiting)", err, len(task.Waiting))
	}
	no := false
	ids, e := s.Restrict(ctx, j.ID, 1, team.Grant{MemberID: g.MemberID, ReadWorkspace: &no})
	if e != nil || len(ids) != 1 {
		t.Fatal("invalidations", ids, e)
	}
	if d, _, e := s.Authorize(ctx, j.ID, req, v); d != "reject" || e != nil {
		t.Fatal("consumed revoked decision", d, e)
	}
	m.ApprovalID = "read2"
	m.Operation = "read_file"
	if d, _, e := s.Authorize(ctx, j.ID, req, 0); d != "reject" || e != nil {
		t.Fatal("read despite revocation", d, e)
	}
	if _, e = s.Restrict(ctx, j.ID, 2, g); e == nil {
		t.Fatal("grant broadened")
	}
	if e = s.SetPolicy(ctx, j.ID, 1, "edit", "report", "key"); e == nil {
		t.Fatal("policy bypass")
	}
}
