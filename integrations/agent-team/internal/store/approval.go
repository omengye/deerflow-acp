package store

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/acp"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

// ObserveCeiling records reductions across all scopes of a participant,
// including future waves and callbacks from other coordinator processes.
func (s *Store) ObserveCeiling(ctx context.Context, id, permission string) (Scope, error) {
	sc, err := scopeTx(ctx, s.db, id)
	if err != nil {
		return sc, err
	}
	if sc.Ceiling == team.Ceiling(permission, sc.Member.Permission, sc.Ceiling) {
		return sc, nil
	}
	err = s.tx(ctx, func(tx *sql.Tx) error {
		var e error
		sc, e = scopeTx(ctx, tx, id)
		if e != nil {
			return e
		}
		cap := team.Ceiling(permission, sc.Member.Permission, sc.Ceiling)
		if cap == sc.Ceiling {
			return nil
		}
		var delta int
		if sc.Ceiling != "" {
			delta = 1
		}
		if _, e = tx.ExecContext(ctx, "UPDATE run_members SET ceiling=?,revision=revision+? WHERE run_id=? AND member_id=?", cap, delta, sc.RunID, sc.Member.ID); e != nil {
			return e
		}
		if _, e = tx.ExecContext(ctx, "UPDATE request_scopes SET ceiling=?,policy_revision=policy_revision+? WHERE run_id=? AND member_id=?", cap, delta, sc.RunID, sc.Member.ID); e != nil {
			return e
		}
		if delta != 0 {
			if _, e = invalidate(ctx, tx, sc.RunID, sc.Member.ID); e != nil {
				return e
			}
		}
		sc.Ceiling = cap
		sc.Revision += int64(delta)
		return eventTx(ctx, tx, sc.Member.TeamID, "", id, "ceiling", cap, s.now())
	})
	return sc, err
}

// The coordinator and the execution node can have different host OSes.
// The node checks the actual volume and each component before opening it.
func validExternalTarget(target string) bool {
	p := strings.ReplaceAll(target, `\`, "/")
	if len(p) >= 3 && (p[0] >= 'a' && p[0] <= 'z' || p[0] >= 'A' && p[0] <= 'Z') && p[1] == ':' {
		p = p[2:]
	}
	return strings.HasPrefix(p, "/") && p != "/." && fs.ValidPath(p[1:]) && !strings.ContainsAny(p, ":*?\x00")
}

// authorization never uses a display name, prompt text, or unverified path.
func authorization(sc Scope, j team.Job, req *acp.PermissionRequest) string {
	b, g, m := sc.Binding, sc.Grant, req.Meta.DeerFlow
	if !b.Valid || sc.Kind != "work" || b.Effective.Purpose != sc.Purpose || b.Effective.Artifact != sc.Artifact || j.ScopeID != b.Scope || j.SessionID != b.SessionID || j.SessionID != req.SessionID ||
		j.MemberID != sc.Member.ID || j.TeamID != sc.Member.TeamID || j.ToolKey != sc.Connection || j.RunID == "" || j.RunID != m.ExecutionRunID ||
		m.BindingID != b.ID || m.ConfigVersion != b.Version || m.ToolCallID == "" || m.ApprovalID == "" || m.ArgumentsDigest == "" ||
		m.ResourceIdentity == "" || m.ResourceIdentity != b.Resource || m.Operation == "" || len(m.CredentialForm) > 0 {
		return "deny"
	}
	// File tools and a shell's identified document operands require matching
	// rights on both the node and this live membership. A narrowed task may
	// never turn its single-file or directory grant into an external write.
	if m.ExternalDocumentRead || m.ExternalDocumentWrite {
		if !m.TrustedBuiltin || m.MCPServer != "" || m.MCPTool != "" || sc.Ceiling == "deny" || ReviewOnly(sc.Member, sc.Purpose) ||
			m.ExternalDocumentRead && !g.Reads() || m.ExternalDocumentWrite && !slices.Contains(g.WriteDirectories, ".") {
			return "deny"
		}
	}
	basic, allowed := false, false
	switch {
	case m.TrustedBuiltin && m.MCPServer == "" && m.MCPTool == "":
		switch m.Operation {
		case "read_file", "ls", "glob", "grep", "list_directory", "search_files":
			basic = g.Reads()
		case "write_file", "edit_file", "str_replace":
			targetAllowed := g.ContainsPath(m.NormalizedTarget)
			if m.ExternalDocumentWrite {
				targetAllowed = validExternalTarget(m.NormalizedTarget)
			}
			allowed = !ReviewOnly(sc.Member, sc.Purpose) && targetAllowed && m.ExpectedFileVersion != ""
		case "web_search", "web_fetch":
			allowed = slices.Contains(g.WebTools, m.Operation)
		case "present_files":
			// Presenting an output reads the workspace and requires a separate
			// tool grant. A low-risk verdict cannot supply either permission.
			allowed = !ReviewOnly(sc.Member, sc.Purpose) && g.Reads() && slices.Contains(g.ExtraTools, m.Operation) &&
				!m.ExternalDocumentRead && !m.ExternalDocumentWrite
		default:
			allowed = !ReviewOnly(sc.Member, sc.Purpose) && slices.Contains(g.ExtraTools, m.Operation)
		}
	case !m.TrustedBuiltin && m.MCPServer == "agent-team":
		switch m.MCPTool {
		case "read_team_result", "read_team_context":
			basic = true
		case "submit_verdict":
			basic = sc.Artifact != "" && (sc.Purpose == "review" || sc.Purpose == "fact_check")
		case "send_member":
			allowed = len(g.DelegateTo) > 0 && !ReviewOnly(sc.Member, sc.Purpose)
		}
	case !m.TrustedBuiltin && m.MCPServer != "" && m.MCPTool != "":
		allowed = !ReviewOnly(sc.Member, sc.Purpose) && (slices.Contains(g.ExtraTools, m.MCPServer+"/"+m.MCPTool) || slices.Contains(g.MCPServers, m.MCPServer))
	}
	if !(allowed || basic) || sc.Ceiling == "" {
		return "deny"
	}
	// A material-only member may still inspect its assigned material. Never
	// treat a missing risk assessment from an older node as a low-risk call.
	switch sc.Ceiling {
	case "deny":
		if basic && !m.RequiresHuman && m.Risk == "low" {
			return "allow_once"
		}
		return "deny"
	case "ask":
		return "ask"
	case "auto":
		if m.ReviewDecision == "DENY" {
			return "deny"
		}
		if m.RequiresHuman || m.Risk != "low" && !(m.Risk == "high" && m.ReviewDecision == "ALLOW") {
			return "ask"
		}
	case "full_access":
		if m.RequiresHuman {
			return "ask"
		}
	default:
		return "deny"
	}
	return "allow_once"
}

// Only the coordinator offers this option. The node always receives the
// original one-use answer after its live role, scope and grant are verified.
const rememberTeam = "remember_team"

func teamApprovalKey(sc Scope, req *acp.PermissionRequest) string {
	m, e := req.Meta.DeerFlow, sc.Binding.Effective
	if !m.CanRemember || !m.TrustedBuiltin || m.RequiresHuman || m.MCPServer != "" ||
		m.MCPTool != "" || m.ArgumentsDigest == "" || (m.Risk != "low" && m.Risk != "high") ||
		e.NodeID == "" || e.WorkspaceKey == "" || sc.Connection == "" {
		return ""
	}
	for _, o := range req.Options {
		if o.OptionID == rememberTeam {
			return ""
		}
	}
	// Exclude per-run identifiers. Workspace, member incarnation, role and
	// effective rights must all match. Never store raw arguments in this table.
	profile := sc.Prepared.Key // preflight ToolKey excludes the ephemeral session ID
	if profile == "" {
		profile = sc.Connection
	}
	return team.Identity("team-approval-v1", sc.Member.TeamID, encode(sc.Member),
		profile, e.NodeID, e.WorkspaceKey, e.Role, e.RoleRevision,
		e.ToolPolicyDigest, e.SkillPolicyDigest, sc.Ceiling, sc.Purpose, encode(sc.Grant),
		m.Operation, m.Risk, m.ArgumentsDigest, m.NormalizedTarget, m.ExpectedFileVersion)
}

func (s *Store) ClearApprovals(ctx context.Context, teamID string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM team_remembered_approvals WHERE team_id=?", teamID)
	return err
}

// Authorize is the serialization point shared with restrict and cancellation.
// version zero opens a new callback. A later call consumes only its exact decision.
func (s *Store) Authorize(ctx context.Context, id string, req *acp.PermissionRequest, version int64) (string, int64, error) {
	result := "reject"
	var pending int64
	_, err := s.change(ctx, id, func(tx *sql.Tx, j *team.Job) (bool, error) {
		sc, err := scopeTx(ctx, tx, j.ScopeID)
		if err != nil {
			return false, err
		}
		policy, err := policyTx(ctx, tx, j.Root)
		if err != nil {
			return false, err
		}
		if policy.Cancelling {
			return false, nil
		}
		mode := authorization(sc, *j, req)
		m := req.Meta.DeerFlow
		once := req.Option("allow_once")
		if once == "" || once == req.Option("reject_once") || req.Option("reject_once") == "" {
			mode = "deny"
		}
		key := ""
		if mode == "ask" {
			key = teamApprovalKey(sc, req)
		}
		digest := team.Identity(j.ID, j.RunID, j.ScopeID, fmt.Sprint(sc.Attempt), encode(m), encode(req.Options))
		if version > 0 {
			if j.Status != team.StatusWaitingInput || j.Decision == "" {
				return false, nil
			}
			save := key != "" && j.Decision == rememberTeam
			if j.ApprovalVersion == version && mode != "deny" && (j.Decision == once || save) {
				result = once
			}
			res, err := tx.ExecContext(ctx, `UPDATE team_approvals SET state=? WHERE job_id=? AND approval_id=? AND version=? AND revision=? AND digest=? AND state='waiting'`, "sending:"+result, id, m.ApprovalID, version, sc.Revision, digest)
			if err != nil {
				return false, err
			}
			if n, _ := res.RowsAffected(); n != 1 {
				result = "reject"
			} else if save && result == once {
				if _, err = tx.ExecContext(ctx, "INSERT OR IGNORE INTO team_remembered_approvals(team_id,digest) VALUES(?,?)", j.TeamID, key); err != nil {
					return false, err
				}
			}
			j.Status, j.Permission, j.Decision = team.StatusRunning, "", ""
			return true, eventTx(ctx, tx, j.TeamID, j.Root, id, "approval", "sending:"+result, s.now())
		}
		if j.Status != team.StatusRunning {
			return false, nil
		}
		if key != "" {
			var remembered bool
			if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM team_remembered_approvals WHERE team_id=? AND digest=?)", j.TeamID, key).Scan(&remembered); err != nil {
				return false, err
			}
			if remembered {
				mode = "allow_once"
			}
		}
		if mode == "allow_once" {
			result = once
		}
		state := "sending:" + result
		if mode == "ask" {
			state = "waiting"
			pending = j.ApprovalVersion + 1
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO team_approvals(job_id,approval_id,revision,version,digest,state,call_id,operation,target) VALUES(?,?,?,?,?,?,?,?,?)
 ON CONFLICT(job_id,approval_id) DO UPDATE SET version=excluded.version,state=excluded.state,revision=excluded.revision
 WHERE team_approvals.state='interrupted' AND team_approvals.digest=excluded.digest AND excluded.version>team_approvals.version`, id, m.ApprovalID, sc.Revision, pending, digest, state, m.ToolCallID, m.Operation, m.NormalizedTarget)
		if err != nil {
			return false, err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return false, team.Invalid("stale approval")
		}
		if pending != 0 {
			opts := []acp.PermissionOption{}
			for _, o := range req.Options {
				if o.Kind == "allow_once" && o.OptionID == once {
					opts = append(opts, o)
				}
			}
			if key != "" {
				opts = append(opts, acp.PermissionOption{Kind: rememberTeam, OptionID: rememberTeam, Name: "Remember identical calls for this member and workspace"})
			}
			j.Permission = encode(map[string]any{"title": m.Operation, "description": req.Description, "subject": req.Subject, "options": opts, "approval": m, "policyRevision": sc.Revision, "scopeId": sc.ID, "attempt": sc.Attempt})
			j.Status, j.Decision, j.ApprovalVersion = team.StatusWaitingInput, "", pending
		}
		if mode == "allow_once" {
			if err = eventTx(ctx, tx, j.TeamID, j.Root, id, "auto_approved", m.Operation, s.now()); err != nil {
				return false, err
			}
		}
		if err = eventTx(ctx, tx, j.TeamID, j.Root, id, "approval", state, s.now()); err != nil {
			return false, err
		}
		return pending != 0, nil
	})
	if err != nil {
		return "reject", 0, err
	}
	return result, pending, nil
}
