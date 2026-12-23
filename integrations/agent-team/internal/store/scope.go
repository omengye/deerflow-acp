package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/acp"
	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

// Prepared contains only authenticated selections, never node secrets.
type Prepared struct {
	Key, Ceiling     string
	Work, Coordinate acp.Resolution
}
type RunInput struct {
	Approval             string              `json:"approval,omitempty"`
	Policy               string              `json:"-"`
	Inherit              bool                `json:"-"`
	MemberIDs            []string            `json:"memberIds"`
	Grants               []team.Grant        `json:"grants,omitempty"`
	ExpectedTeamRevision int64               `json:"expectedTeamRevision,omitempty"`
	Prepared             map[string]Prepared `json:"-"`
}
type Scope struct {
	ID, RunID, Kind, Purpose, Artifact, Ceiling, Connection string
	Attempt                                                 int
	Member                                                  team.Member
	Roster                                                  []team.Member
	Grant                                                   team.Grant
	Prepared                                                Prepared
	Revision                                                int64
	Binding                                                 acp.Binding
}

func encode(v any) string { b, _ := json.Marshal(v); return string(b) }

// A central plan binds the actual activity. A standalone explicit send
// has no step purpose and retains its own seat restriction.
func ReviewOnly(m team.Member, purpose string) bool {
	return purpose == "review" || purpose == "fact_check" || purpose == "" && m.Seat == "reviewer"
}

func (in RunInput) Validate(roster []team.Member, central bool) (map[string]team.Grant, error) {
	gs := map[string]team.Grant{}
	if len(in.MemberIDs) == 0 || len(in.MemberIDs) > team.MaxMembers {
		return nil, team.Invalid("invalid participants")
	}
	for _, id := range in.MemberIDs {
		m, ok := FindMember(roster, id)
		if !ok || m.ID != id || m.Removed || gs[id].MemberID != "" {
			return nil, team.Invalid("invalid or duplicate memberId")
		}
		gs[id] = team.Grant{MemberID: id}
	}
	seen := map[string]bool{}
	for _, g := range in.Grants {
		if gs[g.MemberID].MemberID == "" || seen[g.MemberID] {
			return nil, team.Invalid("invalid or duplicate grant memberId")
		}
		m, _ := FindMember(roster, g.MemberID)
		if err := g.Validate(ReviewOnly(m, StepPurpose(in.Policy, m)) || !central && m.Seat == "reviewer", central); err != nil {
			return nil, err
		}
		seen[g.MemberID] = true
		gs[g.MemberID] = g
	}
	for _, g := range gs {
		for _, id := range g.DelegateTo {
			if id == g.MemberID || gs[id].MemberID == "" {
				return nil, team.Invalid("invalid delegation target")
			}
			if sub, ok := g.Delegable[id]; ok && !sub.SubsetOf(gs[id]) {
				return nil, team.Invalid("delegation exceeds target grant")
			}
		}
	}
	return gs, nil
}

func addScope(ctx context.Context, tx *sql.Tx, r EnqueueRequest, roster []team.Member, m team.Member, id, root string) error {
	run := r.RunID
	if run == "" {
		run = root
	}
	in := r.Input
	kind := r.Kind
	if kind == "" {
		kind = "work"
	}
	var parent Scope
	if r.SourceScope != "" {
		var err error
		parent, err = scopeTx(ctx, tx, r.SourceScope)
		if err != nil {
			return err
		}
		if parent.Kind != "work" || !slices.Contains(parent.Grant.DelegateTo, m.ID) {
			return team.Invalid("delegation not granted")
		}
		run = parent.RunID
	} else {
		var exists bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM run_members WHERE run_id=?)", run).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			if in.ExpectedTeamRevision != 0 {
				t, err := teamTx(ctx, tx, r.TeamID)
				if err != nil {
					return err
				}
				if t.Revision != in.ExpectedTeamRevision {
					return conflict(t.Revision)
				}
			}
			if len(in.MemberIDs) == 0 {
				in.MemberIDs = []string{m.ID}
			}
			if r.Target != "" && len(in.Grants) == 0 {
				in.Grants = []team.Grant{{MemberID: m.ID, WriteFiles: []string{r.Target}}}
			}
			gs, err := in.Validate(roster, r.RunID != "")
			if err != nil {
				return err
			}
			for i, mid := range in.MemberIDs {
				mem, _ := FindMember(roster, mid)
				prep := in.Prepared[mid]
				cap := ""
				if prep.Ceiling != "" {
					cap = team.Ceiling(prep.Ceiling, mem.Permission, in.Approval)
				} else if in.Approval != "" {
					cap = team.Ceiling(in.Approval, mem.Permission)
				}
				if _, err = tx.ExecContext(ctx, `INSERT INTO run_members(run_id,team_id,first_root,member_id,seq,snapshot,grant_json,prepared,ceiling) VALUES(?,?,?,?,?,?,?,?,?)`, run, r.TeamID, id, mid, i, encode(mem), encode(gs[mid]), encode(prep), cap); err != nil {
					return err
				}
			}
		}
	}
	var snap, grant, cap string
	var revision int64
	if err := tx.QueryRowContext(ctx, `SELECT snapshot,grant_json,ceiling,revision FROM run_members WHERE team_id=? AND run_id=? AND member_id=?`, r.TeamID, run, m.ID).Scan(&snap, &grant, &cap, &revision); err != nil {
		return team.Invalid("member outside run")
	}
	var member team.Member
	if json.Unmarshal([]byte(snap), &member) != nil || member.Incarnation != m.Incarnation || member.Profile != m.Profile {
		return team.Invalid("member identity changed")
	}
	if kind == "coordinate" {
		no := false
		grant = encode(team.Grant{MemberID: m.ID, ReadWorkspace: &no})
	}
	if r.SourceScope != "" {
		var base team.Grant
		if err := json.Unmarshal([]byte(grant), &base); err != nil {
			return err
		}
		child, ok := parent.Grant.Delegable[m.ID]
		if !ok {
			child = team.Grant{MemberID: m.ID, ReadWorkspace: base.ReadWorkspace}
		}
		if !child.SubsetOf(base) {
			return team.Invalid("delegation no longer allowed")
		}
		grant = encode(child)
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO request_scopes(scope_id,root,run_id,member_id,snapshot,grant_json,policy_revision,ceiling,execution_kind,purpose,artifact,attempt) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, id, root, run, m.ID, snap, grant, revision, cap, kind, r.Purpose, r.Artifact, max(1, r.Attempt))
	return err
}
func scopeTx(ctx context.Context, q querier, id string) (sc Scope, err error) {
	var snap, g, b, prep string
	sc.ID = id
	err = q.QueryRowContext(ctx, `SELECT s.run_id,s.snapshot,s.grant_json,s.policy_revision,s.ceiling,s.binding,s.connection_key,s.execution_kind,s.purpose,s.artifact,s.attempt,m.prepared FROM request_scopes s JOIN run_members m ON m.run_id=s.run_id AND m.member_id=s.member_id WHERE s.scope_id=?`, id).Scan(&sc.RunID, &snap, &g, &sc.Revision, &sc.Ceiling, &b, &sc.Connection, &sc.Kind, &sc.Purpose, &sc.Artifact, &sc.Attempt, &prep)
	if err != nil {
		return
	}
	if err = json.Unmarshal([]byte(snap), &sc.Member); err != nil {
		return
	}
	if err = json.Unmarshal([]byte(g), &sc.Grant); err != nil {
		return
	}
	if err = json.Unmarshal([]byte(prep), &sc.Prepared); err != nil {
		return
	}
	if b != "" {
		err = json.Unmarshal([]byte(b), &sc.Binding)
	}
	return
}
func (s *Store) Scope(ctx context.Context, id string) (Scope, error) {
	sc, err := scopeTx(ctx, s.db, id)
	if err != nil {
		return sc, err
	}
	rows, err := s.db.QueryContext(ctx, "SELECT snapshot FROM run_members WHERE run_id=? ORDER BY seq", sc.RunID)
	if err != nil {
		return sc, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		var m team.Member
		if err = rows.Scan(&raw); err != nil {
			return sc, err
		}
		if err = json.Unmarshal([]byte(raw), &m); err != nil {
			return sc, err
		}
		sc.Roster = append(sc.Roster, m)
	}
	return sc, rows.Err()
}

func (s *Store) Restrict(ctx context.Context, run string, rev int64, g team.Grant) ([]string, error) {
	var invalidated []string
	err := s.tx(ctx, func(tx *sql.Tx) error { var err error; invalidated, err = restrictTx(ctx, tx, run, rev, g); return err })
	return invalidated, err
}
func restrictTx(ctx context.Context, tx *sql.Tx, run string, rev int64, g team.Grant) ([]string, error) {
	var raw string
	var current int64
	if err := tx.QueryRowContext(ctx, "SELECT revision,grant_json FROM run_members WHERE run_id=? AND member_id=?", run, g.MemberID).Scan(&current, &raw); err != nil {
		return nil, err
	}
	if rev != current {
		return nil, conflict(current)
	}
	var prev team.Grant
	if err := json.Unmarshal([]byte(raw), &prev); err != nil {
		return nil, err
	}
	if g.Validate(false, false) != nil || !g.SubsetOf(prev) {
		return nil, team.Invalid("grant can only be narrowed")
	}
	if _, err := tx.ExecContext(ctx, "UPDATE run_members SET grant_json=?,revision=revision+1 WHERE run_id=? AND member_id=?", encode(g), run, g.MemberID); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT scope_id,grant_json FROM request_scopes WHERE run_id=? AND member_id=?", run, g.MemberID)
	if err != nil {
		return nil, err
	}
	changes := map[string]team.Grant{}
	for rows.Next() {
		var id, content string
		var before team.Grant
		if err = rows.Scan(&id, &content); err != nil {
			rows.Close()
			return nil, err
		}
		if err = json.Unmarshal([]byte(content), &before); err != nil {
			rows.Close()
			return nil, err
		}
		if g.SubsetOf(before) {
			changes[id] = g
		} else if before.SubsetOf(g) {
			changes[id] = before
		} else {
			read := g.Reads() && before.Reads()
			changes[id] = team.Grant{MemberID: g.MemberID, ReadWorkspace: &read}
		}
	}
	if err = rows.Close(); err != nil {
		return nil, err
	}
	for id, grant := range changes {
		if _, err = tx.ExecContext(ctx, "UPDATE request_scopes SET grant_json=?,policy_revision=policy_revision+1 WHERE scope_id=?", encode(grant), id); err != nil {
			return nil, err
		}
	}
	return invalidate(ctx, tx, run, g.MemberID)
}
func invalidate(ctx context.Context, tx *sql.Tx, run, member string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `UPDATE jobs SET decision='reject',approval_version=approval_version+1 WHERE scope_id IN (SELECT scope_id FROM request_scopes WHERE run_id=? AND member_id=?) AND status='waiting_input' RETURNING id`, run, member)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

var ErrBusyWorkspace = errors.New("workspace already leased")

func lease(ctx context.Context, tx *sql.Tx, j team.Job, w team.WorkspaceIdentity, sc Scope) error {
	if w.Key == "" || w.NodeID == "" {
		return team.Invalid("missing workspace identity")
	}
	rows, err := tx.QueryContext(ctx, "SELECT workspace FROM workspace_leases WHERE job_id<>?", j.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		var prev team.WorkspaceIdentity
		if err = rows.Scan(&raw); err != nil {
			return err
		}
		if json.Unmarshal([]byte(raw), &prev) != nil || prev.Conflicts(w) {
			return ErrBusyWorkspace
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO workspace_leases(workspace_key,workspace,job_id,generation,attempt) VALUES(?,?,?,?,?)", w.Key, encode(w), j.ID, team.Identity(j.ID, sc.Binding.ID), sc.Attempt)
	return err
}
func (s *Store) HasSubmission(ctx context.Context, id string) (bool, error) {
	var seen bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jobs WHERE id=? UNION ALL SELECT 1 FROM tombstones WHERE id=?)`, id, id).Scan(&seen)
	return seen, err
}

type RunSummary struct {
	Root             string   `json:"root"`
	ID               string   `json:"teamRunId"`
	Participants     []string `json:"participants"`
	Lead             string   `json:"leadId"`
	CompletionPolicy string   `json:"completionPolicy"`
	Status           string   `json:"status"`
}

func (s *Store) RunSummary(ctx context.Context, id string) (RunSummary, error) {
	r, err := readRun(s.db.QueryRowContext(ctx, "SELECT data FROM task_runs WHERE id=?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return RunSummary{}, ErrNotFound
	}
	return RunSummary{Root: r.Thread, ID: id, Participants: r.Input.MemberIDs, Lead: r.LeadID, CompletionPolicy: r.CompletionPolicy, Status: r.Status}, err
}
