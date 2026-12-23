package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/acp"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/config"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/store"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/tools"
)

func workspace(p config.Profile) string {
	if p.Workspace == "" {
		return "/remote"
	}
	return p.Workspace
}
func executionSeat(m team.Member, purpose string) string {
	if store.ReviewOnly(m, purpose) {
		return "reviewer"
	}
	if m.Seat == "reviewer" {
		return "worker"
	}
	return m.Seat
}
func selection(m team.Member, cap, kind string, g team.Grant) acp.Selection {
	if kind == "coordinate" {
		no := false
		g = team.Grant{MemberID: m.ID, ReadWorkspace: &no}
	}
	return acp.Selection{Role: m.Role, Seat: m.Seat, Model: m.Model, ReasoningEffort: m.ReasoningEffort, Permission: cap, ExecutionKind: kind, Grant: g, Purposes: []string{"deliverable", "review", "research", "draft", "fact_check", "pro", "con", "work"}}
}

// Preflight batches all selected roles on a profile. Never keep a SQLite
// transaction open while starting a Bridge or resolving a route.
func Preflight(ctx context.Context, cfg *config.Config, roster []team.Member, in store.RunInput, central bool) (map[string]store.Prepared, error) {
	grants, err := in.Validate(roster, central)
	if err != nil {
		return nil, err
	}
	if central {
		in.Approval, err = team.ThreadApproval(in.Approval)
		if err != nil {
			return nil, err
		}
	}
	grouped := map[string][]team.Member{}
	lead := ""
	for _, id := range in.MemberIDs {
		m, _ := store.FindMember(roster, id)
		grouped[m.Profile] = append(grouped[m.Profile], m)
		if lead == "" || m.Seat == "lead" {
			lead = id
		}
	}
	out := map[string]store.Prepared{}
	for profile, ms := range grouped {
		p, ok := cfg.Profiles[profile]
		if !ok {
			return nil, team.Invalid("profile unavailable: %s", profile)
		}
		err = func() error {
			cctx, cancel := context.WithTimeout(ctx, p.StartTimeout())
			defer cancel()
			c, err := BridgeDialer(cfg)(cctx, p)
			if err != nil {
				return err
			}
			defer c.Close()
			var batch []acp.Selection
			for _, m := range ms {
				cap := team.Ceiling(p.Permission, m.Permission, in.Approval)
				work := selection(m, cap, "work", grants[m.ID])
				if central {
					work.Seat = executionSeat(m, store.StepPurpose(in.Policy, m))
					if in.Inherit {
						if m.Role == "" && m.Permission != "deny" {
							return team.Invalid("成员 %s 必须绑定子代理角色", m.Name)
						}
						work.Inherit = true
						work.MCPServers = p.ExternalMCPNames()
					}
				}
				batch = append(batch, work)
				if central && len(in.MemberIDs) > 1 && lead == m.ID {
					batch = append(batch, selection(m, cap, "coordinate", grants[m.ID]))
				}
			}
			items, err := c.ResolveTeam(cctx, workspace(p), batch)
			if err != nil {
				return err
			}
			for i, item := range items {
				sel := batch[i]
				prep := out[sel.MemberID]
				prep.Key = p.ToolKey("")
				prep.Ceiling = sel.Permission
				if sel.ExecutionKind == "work" {
					prep.Work = item
				} else {
					prep.Coordinate = item
				}
				out[sel.MemberID] = prep
			}
			return nil
		}()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", profile, err)
		}
	}
	return out, nil
}
func bindingMarker(secret []byte, sc *store.Scope) acp.Marker {
	return acp.Marker{Kind: sc.Kind, Scope: sc.ID, Request: team.Identity("bind", sc.ID), Proof: tools.ScopeToken(secret, "owner:"+sc.Member.TeamID, sc.Member.ID, sc.ID)}
}

func (s *Service) managed(ctx context.Context, c *conn, p config.Profile, owner team.Job, sc *store.Scope, w *team.WorkspaceIdentity) (string, error) {
	m := sc.Member
	if sc.Prepared.Key != "" && sc.Prepared.Key != p.ToolKey("") {
		return "", team.Invalid("profile identity changed")
	}
	secret, err := s.store.MCPSecret(ctx)
	if err != nil {
		return "", err
	}
	marker := bindingMarker(secret, sc)
	var servers []acp.MCPServer
	if sc.Kind == "work" {
		servers = s.mcpServers(m, p, sc.ID)
		for _, name := range p.ExternalMCPNames() {
			servers = append(servers, acp.MCPServer{Type: "http", Name: name, URL: p.ExternalMCP[name]})
		}
	}
	cwd := workspace(p)
	info, err := c.client.TeamCapabilities(ctx, cwd)
	if err != nil {
		return "", err
	}
	raw, _ := json.Marshal(info)
	if err = json.Unmarshal(raw, w); err != nil {
		return "", err
	}
	w.LocalRoot = ""
	if !p.IsRemote() {
		root, err := filepath.EvalSymlinks(cwd)
		if err != nil {
			return "", err
		}
		root, err = filepath.Abs(root)
		if err != nil {
			return "", err
		}
		w.LocalRoot = filepath.ToSlash(root)
		if runtime.GOOS == "windows" {
			w.LocalRoot = strings.ToLower(w.LocalRoot)
		}
	}
	if owner.SessionID != "" {
		b := sc.Binding
		if !b.Valid || owner.SessionID != b.SessionID || b.Effective.NodeID != w.NodeID || b.Effective.WorkspaceKey != w.Key {
			return "", acp.ErrTeamMode
		}
		if !c.open[b.SessionID] {
			err = c.client.ResumeManaged(ctx, cwd, servers, marker, b)
		} else {
			err = c.client.VerifyManaged(ctx, marker, b)
		}
		if err != nil {
			if errors.Is(err, acp.ErrBindingChanged) {
				c.open[b.SessionID] = true
			}
			return "", err
		}
		c.open[b.SessionID] = true
		return b.SessionID, nil
	}
	sel := selection(m, sc.Ceiling, sc.Kind, sc.Grant)
	if sc.Kind == "work" {
		sel.Seat = executionSeat(m, sc.Purpose)
	}
	plans, err := c.client.ResolveAtNode(ctx, cwd, info, []acp.Selection{sel})
	if err != nil {
		return "", err
	}
	expected := sc.Prepared.Work
	if sc.Kind == "coordinate" {
		expected = sc.Prepared.Coordinate
	}
	actual := plans[0]
	if actual.Effective.NodeID != w.NodeID || actual.Effective.WorkspaceKey != w.Key {
		return "", acp.ErrTeamMode
	}
	if expected.PlanDigest != "" {
		a, b := actual.Effective, expected.Effective
		if sc.Revision > 1 || owner.SourceMemberID != "" {
			a.ApprovalMode = b.ApprovalMode
		}
		if a != b || sc.Revision == 1 && owner.SourceMemberID == "" && actual.PlanDigest != expected.PlanDigest {
			return "", team.Invalid("binding_mismatch: plan changed")
		}
	}
	id, version, err := c.client.NewManaged(ctx, cwd, servers, marker)
	if err != nil {
		return "", err
	}
	pending, err := c.client.TeamBinding(ctx, id, marker)
	if err == nil && pending.ID != "" {
		if !pending.Valid || pending.PlanDigest != actual.PlanDigest || pending.Effective.Purpose != sc.Purpose || pending.Effective.Artifact != sc.Artifact {
			err = acp.ErrTeamMode
		} else {
			sc.Binding = pending
		}
	} else if err == nil {
		sc.Binding, err = c.client.BindTeam(ctx, id, version, marker, sel, actual, sc.Purpose, sc.Artifact)
	}
	if err != nil {
		// An ambiguous transport error may hide a successful bind. Keep it
		// for lookup. Only discard an authenticated, provably unused session.
		if errors.Is(err, acp.ErrTeamMode) && owner.Status == team.StatusQueued && c.client.DiscardUnusedTeam(ctx, id, marker) == nil {
			return "", team.Invalid("binding_mismatch: discarded unused team session")
		}
		_ = c.client.CloseSession(ctx, id)
		return "", err
	}
	c.open[id] = true
	return id, nil
}
