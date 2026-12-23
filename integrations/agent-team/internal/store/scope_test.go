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
	_, readVersion, err := s.Authorize(ctx, j.ID, req, 0)
	if err != nil || readVersion == 0 {
		t.Fatal("Ask must also gate workspace reads", err)
	}
	if _, err = s.Decide(ctx, j.ID, "yes", readVersion); err != nil {
		t.Fatal(err)
	}
	if d, _, err := s.Authorize(ctx, j.ID, req, readVersion); d != "yes" || err != nil {
		t.Fatalf("read: %s %v", d, err)
	}
	// The worker may reject the call locally before dispatch. No effect
	// acknowledgement is required to close this approval or request another.
	if task, err := s.Task(ctx, j.Root); err != nil || len(task.Waiting) != 0 {
		t.Fatalf("answered approval still waiting: %v", err)
	}
	if d, _, err := s.Authorize(ctx, j.ID, req, readVersion); err != nil || d != "reject" {
		t.Fatalf("previous permission replayed: %s %v", d, err)
	}
	m.ApprovalID = "write"
	m.ToolCallID = "second-call"
	m.Operation = "str_replace"
	m.NormalizedTarget = "report"
	m.ExpectedFileVersion = "v"
	_, v, e := s.Authorize(ctx, j.ID, req, 0)
	if e != nil || v == 0 {
		t.Fatal("expected human approval", e)
	}
	if sc, e := s.ObserveCeiling(ctx, j.ID, "full_access"); e != nil || sc.Ceiling != "ask" {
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

func TestTeamRememberedApprovalScopeAndRevoke(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "team.db")
	reopen := func() *store.Store {
		s, err := store.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := reopen()
	defer func() { s.Close() }()
	tm, err := s.CreateTeam(ctx, "memory", "team", "goal", []store.NewMember{{Name: "A", Profile: "p"}, {Name: "B", Profile: "p"}})
	if err != nil {
		t.Fatal(err)
	}
	ms, err := s.Members(ctx, tm.ID)
	if err != nil {
		t.Fatal(err)
	}
	check := func(id string, who int, workspace, args, mode, choice string, forced bool) {
		t.Helper()
		member := ms[who]
		j, _, err := s.Enqueue(ctx, store.EnqueueRequest{TeamID: tm.ID, Member: member.Name, RequestKey: id, Text: "read", Access: "review", Input: store.RunInput{MemberIDs: []string{member.ID}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = s.ObserveCeiling(ctx, j.ID, mode); err != nil {
			t.Fatal(err)
		}
		b := acp.Binding{Scope: j.ID, SessionID: "session" + id, ID: "binding" + id, Valid: true, Version: 2, Resource: "resource", Digest: "digest"}
		b.Effective = acp.Effective{ExecutionKind: "work", NodeID: "node", WorkspaceKey: workspace}
		if _, err = s.FreezeManaged(ctx, j.ID, "input", "connection", b, team.WorkspaceIdentity{NodeID: "node", Key: workspace}); err != nil {
			t.Fatal(err)
		}
		if _, err = s.Admitted(ctx, j.ID, "user"+id, "run"+id); err != nil {
			t.Fatal(err)
		}
		req := &acp.PermissionRequest{SessionID: b.SessionID, Options: []acp.PermissionOption{{Kind: "allow_once", OptionID: "yes"}, {Kind: "reject_once", OptionID: "no"}}}
		m := &req.Meta.DeerFlow
		m.BindingID, m.ResourceIdentity, m.ConfigVersion = b.ID, b.Resource, b.Version
		m.ToolCallID, m.ExecutionRunID, m.ArgumentsDigest, m.ApprovalID = "tool"+id, "run"+id, args, "read"+id
		m.Operation, m.TrustedBuiltin, m.Risk, m.CanRemember, m.RequiresHuman = "read_file", true, "high", true, forced
		d, v, err := s.Authorize(ctx, j.ID, req, 0)
		if err != nil || (v == 0) != (choice == "") {
			t.Fatalf("%s: %s version %d err %v", id, d, v, err)
		}
		if v != 0 {
			if forced {
				if _, err = s.Decide(ctx, j.ID, "remember_team", v); err == nil {
					t.Fatal("remembered forced approval")
				}
			}
			if _, err = s.Decide(ctx, j.ID, choice, v); err != nil {
				t.Fatal(err)
			}
			d, _, err = s.Authorize(ctx, j.ID, req, v)
		}
		if err != nil || d != "yes" {
			t.Fatalf("expected single-use decision for %s: %v %v", id, d, err)
		}
		if _, err = s.Finish(ctx, j.ID, team.StatusCompleted, "ok", ""); err != nil {
			t.Fatal(err)
		}
	}
	check("once", 0, "w", "args", "ask", "yes", false)
	check("remember", 0, "w", "args", "ask", "remember_team", false)
	s.Close()
	s = reopen()
	check("again", 0, "w", "args", "ask", "", false)
	check("member", 1, "w", "args", "ask", "yes", false)
	check("workspace", 0, "other", "args", "ask", "yes", false)
	check("arguments", 0, "w", "different", "ask", "yes", false)
	check("forced", 0, "w", "args", "ask", "yes", true)
	if err = s.ClearApprovals(ctx, tm.ID); err != nil {
		t.Fatal(err)
	}
	check("revoked", 0, "w", "args", "ask", "yes", false)
	check("auto", 0, "w", "args", "auto", "remember_team", false)
	check("high", 0, "w", "args", "auto", "", false)
}
