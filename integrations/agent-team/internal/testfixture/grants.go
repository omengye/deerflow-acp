// Package testfixture provides explicit capabilities for handoff fixtures.
package testfixture

import (
	"context"
	"testing"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/acp"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/config"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/store"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/tools"
)

func Peer(id string) store.RunInput {
	a, b := team.Identity(id, "member", "a"), team.Identity(id, "member", "b")
	return store.RunInput{MemberIDs: []string{a, b}, Grants: []team.Grant{{MemberID: a, DelegateTo: []string{b}}}}
}
func Chain(id string) store.RunInput {
	in := Peer(id)
	b, c := in.MemberIDs[1], team.Identity(id, "member", "c")
	in.MemberIDs = append(in.MemberIDs, c)
	child := team.Grant{MemberID: b, DelegateTo: []string{c}}
	in.Grants[0].Delegable = map[string]team.Grant{b: child}
	in.Grants = append(in.Grants, child)
	return in
}

func Freeze(t *testing.T, ctx context.Context, c *acp.Client, cfg *config.Config, st *store.Store, j team.Job, input string) team.Job {
	t.Helper()
	sc, err := st.Scope(ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	p := cfg.Profiles[sc.Member.Profile]
	secret, err := st.MCPSecret(ctx)
	if err != nil {
		t.Fatal(err)
	}
	s := acp.Selection{ExecutionKind: "work", Seat: sc.Member.Seat, Grant: sc.Grant, Permission: team.Ceiling(p.Permission)}
	r, err := c.ResolveTeam(ctx, p.Workspace, []acp.Selection{s})
	if err != nil {
		t.Fatal(err)
	}
	m := acp.Marker{Kind: "work", Scope: j.ID, Request: team.Identity("bind", j.ID), Proof: tools.ScopeToken(secret, "owner:"+j.TeamID, j.MemberID, j.ID)}
	servers := []acp.MCPServer{{Type: "stdio", Name: "agent-team", Command: cfg.MCPCommand, Args: []string{"mcp", "--db", cfg.Database, "--team", j.TeamID, "--member", j.MemberID, "--scope", j.ID}}}
	id, version, err := c.NewManaged(ctx, p.Workspace, servers, m)
	if err != nil {
		t.Fatal(err)
	}
	b, err := c.BindTeam(ctx, id, version, m, s, r[0], "", "")
	if err != nil {
		t.Fatal(err)
	}
	frozen, err := st.FreezeManaged(ctx, j.ID, input, p.ToolKey(id), b, team.WorkspaceIdentity{NodeID: b.Effective.NodeID, Key: b.Effective.WorkspaceKey})
	if err != nil {
		t.Fatal(err)
	}
	return frozen
}
