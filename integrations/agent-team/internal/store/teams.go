package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

type NewMember struct {
	Name            string `json:"name"`
	Profile         string `json:"profile"`
	Description     string `json:"description,omitempty"`
	Role            string `json:"role,omitempty"`
	Seat            string `json:"seat,omitempty"`
	Slot            string `json:"slot,omitempty"`
	Model           string `json:"model,omitempty"`
	ReasoningEffort string `json:"reasoningEffort,omitempty"`
	Permission      string `json:"permission,omitempty"`
}

type TeamOptions struct {
	PresetID         string `json:"presetId,omitempty"`
	CompletionPolicy string `json:"completionPolicy,omitempty"`
}

var roleName = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$")

func validateMember(m team.Member) error {
	if m.Role != "" && !roleName.MatchString(m.Role) || m.Slot != "" && !roleName.MatchString(m.Slot) || !slices.Contains([]string{"lead", "worker", "reviewer"}, m.Seat) || !slices.Contains([]string{"", "ask", "auto", "full_access", "deny"}, m.Permission) {
		return team.Invalid("invalid role, slot, seat or permission")
	}
	for _, x := range []string{m.Model, m.ReasoningEffort} {
		if utf8.RuneCountInString(x) > 256 || strings.TrimSpace(x) != x || strings.ContainsAny(x, "\r\n\x00") {
			return team.Invalid("invalid model selection")
		}
	}
	return nil
}

// CreateTeam is idempotent by request key: a retry returns the same team, and
// reusing a key for a different team is rejected.
func (s *Store) CreateTeam(ctx context.Context, requestKey, name, goal string, members []NewMember, opts ...TeamOptions) (team.Team, error) {
	var out team.Team
	key, err := team.Text("request id", requestKey, team.KeyChars)
	if err != nil {
		return out, err
	}
	if name, err = team.Text("team name", name, team.NameChars); err != nil {
		return out, err
	}
	if goal, err = team.OptionalText("team goal", goal, team.GoalChars); err != nil {
		return out, err
	}
	if len(members) > team.MaxMembers {
		return out, team.Invalid("a team has at most %d members", team.MaxMembers)
	}
	id := team.Identity("team", key)
	seen := map[string]bool{}
	clean := make([]team.Member, 0, len(members))
	for _, m := range members {
		c, err := newMember(id, m)
		if err != nil {
			return out, err
		}
		folded := strings.ToLower(c.Name)
		if seen[folded] {
			return out, team.Invalid("member names must be distinct")
		}
		seen[folded] = true
		clean = append(clean, c)
	}
	var options TeamOptions
	if len(opts) > 0 {
		options = opts[0]
	}
	if options.CompletionPolicy == "" {
		options.CompletionPolicy = "free"
	}
	if !slices.Contains([]string{"free", "implementation_review", "research_check", "two_sides"}, options.CompletionPolicy) {
		return out, team.Invalid("invalid completionPolicy")
	}
	leads := 0
	for _, m := range clean {
		if m.Seat == "lead" {
			leads++
		}
	}
	if leads > 1 {
		return out, team.Invalid("only one lead allowed")
	}
	data, _ := json.Marshal([]any{name, goal, clean, options})
	fingerprint := team.Identity("team-create", string(data))
	err = s.tx(ctx, func(tx *sql.Tx) error {
		existing, err := teamTx(ctx, tx, id)
		if err == nil {
			var original string
			if err = tx.QueryRowContext(ctx, "SELECT creation_fingerprint FROM teams WHERE id=?", id).Scan(&original); err != nil {
				return err
			}
			if original != fingerprint {
				return team.Invalid("request_conflict: request id already used for another team")
			}
			out = existing
			return nil
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		now := s.now()
		if _, err = tx.ExecContext(ctx, `INSERT INTO teams(id,name,goal,creation_fingerprint,created_at,preset_id,completion_policy) VALUES(?,?,?,?,?,?,?)`, id, name, goal, fingerprint, stamp(now), options.PresetID, options.CompletionPolicy); err != nil {
			return err
		}
		for i, m := range clean {
			if _, err = tx.ExecContext(ctx, insertMember, id, m.ID, i, m.Name, m.Profile, m.Description, m.Role, m.Seat, m.Slot, m.Permission, m.Model, m.ReasoningEffort); err != nil {
				return err
			}
		}
		out = team.Team{Revision: 1, CompletionPolicy: options.CompletionPolicy, PresetID: options.PresetID, ID: id, Name: name, Goal: goal, CreatedAt: now}
		return nil
	})
	return out, err
}

// newMember validates a member. Its ID follows from the team and the folded
// name, so a member removed and added again keeps its history.
func PreviewMember(teamID string, m NewMember) (team.Member, error) { return newMember(teamID, m) }
func newMember(teamID string, m NewMember) (team.Member, error) {
	n, err := team.Text("member name", m.Name, team.NameChars)
	if err != nil {
		return team.Member{}, err
	}
	p, err := team.Text("member profile", m.Profile, team.KeyChars)
	if err != nil {
		return team.Member{}, err
	}
	desc, err := description(m.Description)
	if err != nil {
		return team.Member{}, err
	}
	if m.Seat == "" {
		m.Seat = "worker"
	}
	out := team.Member{TeamID: teamID, ID: team.Identity(teamID, "member", strings.ToLower(n)), Name: n, Profile: p, Description: desc, Incarnation: 1, Seat: m.Seat, Role: m.Role, Slot: m.Slot, Permission: m.Permission, Model: m.Model, ReasoningEffort: m.ReasoningEffort}
	return out, validateMember(out)
}

func description(d string) (string, error) {
	d = strings.TrimSpace(d)
	if len(d) > 500 {
		return "", team.Invalid("member description is longer than 500 bytes")
	}
	return d, nil
}

const insertMember = `INSERT INTO members(team_id,id,seq,name,profile,description,role,seat,slot,permission,model,reasoning_effort) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`

func teamTx(ctx context.Context, q querier, id string) (team.Team, error) {
	var t team.Team
	var created string
	err := q.QueryRowContext(ctx, `SELECT id,name,goal,created_at,revision,preset_id,completion_policy FROM teams WHERE id=?`, id).Scan(&t.ID, &t.Name, &t.Goal, &created, &t.Revision, &t.PresetID, &t.CompletionPolicy)
	if errors.Is(err, sql.ErrNoRows) {
		return t, ErrNotFound
	}
	t.CreatedAt = parseTime(created)
	return t, err
}

// membersTx returns the current roster; removed members keep their rows so
// history stays attributed.
func membersTx(ctx context.Context, q querier, teamID string) ([]team.Member, error) {
	return queryMembers(ctx, q, `team_id=? AND removed_at='' ORDER BY seq`, teamID)
}

func queryMembers(ctx context.Context, q querier, where string, args ...any) ([]team.Member, error) {
	rows, err := q.QueryContext(ctx, `SELECT team_id,id,name,profile,description,removed_at,incarnation,role,seat,slot,permission,model,reasoning_effort FROM members WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []team.Member
	for rows.Next() {
		var m team.Member
		var removed string
		if err = rows.Scan(&m.TeamID, &m.ID, &m.Name, &m.Profile, &m.Description, &removed, &m.Incarnation, &m.Role, &m.Seat, &m.Slot, &m.Permission, &m.Model, &m.ReasoningEffort); err != nil {
			return nil, err
		}
		m.Removed = removed != ""
		out = append(out, m)
	}
	return out, rows.Err()
}

// FindTeam accepts a team ID or an exact (case-insensitive) team name.
func (s *Store) FindTeam(ctx context.Context, ref string) (team.Team, error) {
	if t, err := teamTx(ctx, s.db, ref); err == nil || !errors.Is(err, ErrNotFound) {
		return t, err
	}
	teams, err := s.Teams(ctx)
	if err != nil {
		return team.Team{}, err
	}
	var found []team.Team
	for _, t := range teams {
		if strings.EqualFold(t.Name, ref) {
			found = append(found, t)
		}
	}
	switch len(found) {
	case 0:
		return team.Team{}, ErrNotFound
	case 1:
		return found[0], nil
	}
	return team.Team{}, team.Invalid("several teams are named %q; use the team ID", ref)
}

func (s *Store) Teams(ctx context.Context) ([]team.Team, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,name,goal,created_at,revision,preset_id,completion_policy FROM teams ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []team.Team
	for rows.Next() {
		var t team.Team
		var created string
		if err = rows.Scan(&t.ID, &t.Name, &t.Goal, &created, &t.Revision, &t.PresetID, &t.CompletionPolicy); err != nil {
			return nil, err
		}
		t.CreatedAt = parseTime(created)
		out = append(out, t)
	}
	return out, rows.Err()
}

// Members returns the current roster.
func (s *Store) Members(ctx context.Context, teamID string) ([]team.Member, error) {
	return membersTx(ctx, s.db, teamID)
}

// AllMembers also returns removed members, to name the authors of history.
func (s *Store) AllMembers(ctx context.Context, teamID string) ([]team.Member, error) {
	return queryMembers(ctx, s.db, `team_id=? ORDER BY seq`, teamID)
}

// FindMember accepts a member ID or a case-insensitive member name.
func FindMember(members []team.Member, ref string) (team.Member, bool) {
	ref = strings.TrimSpace(ref)
	for _, m := range members {
		if m.ID == ref || strings.EqualFold(m.Name, ref) {
			return m, true
		}
	}
	return team.Member{}, false
}

// DeleteTeam removes plugin records only; member conversations stay in their
// daemons. Unfinished jobs must be cancelled first.
func (s *Store) DeleteTeam(ctx context.Context, teamID string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := teamTx(ctx, tx, teamID); err != nil {
			return err
		}
		var pending int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM jobs WHERE team_id=? AND status NOT IN ('completed','failed','cancelled')`, teamID).Scan(&pending); err != nil {
			return err
		}
		if pending > 0 {
			return team.Invalid("cancel or finish the team's %d unfinished jobs first", pending)
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM teams WHERE id=?`, teamID)
		return err
	})
}

// AddMember adds a member to a team, or brings back a removed member with
// the same name. Repeating an identical addition returns the member unchanged.
func (s *Store) AddMember(ctx context.Context, teamID string, nm NewMember, expected ...int64) (team.Member, bool, error) {
	m, err := newMember(teamID, nm)
	if err != nil {
		return m, false, err
	}
	created := false
	err = s.tx(ctx, func(tx *sql.Tx) error {
		t, err := teamTx(ctx, tx, teamID)
		if err != nil {
			return err
		}
		if len(expected) > 0 && t.Revision != expected[0] {
			return conflict(t.Revision)
		}
		roster, err := membersTx(ctx, tx, teamID)
		if err != nil {
			return err
		}
		if cur, ok := FindMember(roster, m.Name); ok {
			if cur.Profile != m.Profile || cur.Description != m.Description || cur.Role != m.Role || cur.Seat != m.Seat || cur.Permission != m.Permission || cur.Model != m.Model || cur.ReasoningEffort != m.ReasoningEffort || cur.Slot != m.Slot {
				return team.Invalid("the team already has a member named %s", cur.Name)
			}
			m = cur
			return nil
		}
		if len(roster) >= team.MaxMembers {
			return team.Invalid("a team has at most %d members", team.MaxMembers)
		}
		var seq int
		if err = tx.QueryRowContext(ctx, `SELECT coalesce(max(seq),-1)+1 FROM members WHERE team_id=?`, teamID).Scan(&seq); err != nil {
			return err
		}
		if err = tx.QueryRowContext(ctx, insertMember+` ON CONFLICT(team_id,id) DO UPDATE SET seq=excluded.seq,name=excluded.name,profile=excluded.profile,description=excluded.description,removed_at='',incarnation=members.incarnation+1,role=excluded.role,seat=excluded.seat,slot=excluded.slot,permission=excluded.permission,model=excluded.model,reasoning_effort=excluded.reasoning_effort RETURNING incarnation`, teamID, m.ID, seq, m.Name, m.Profile, m.Description, m.Role, m.Seat, m.Slot, m.Permission, m.Model, m.ReasoningEffort).Scan(&m.Incarnation); err != nil {
			return err
		}
		created = true
		if err = checkBudgetTx(ctx, tx, teamID); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE teams SET revision=revision+1 WHERE id=?", teamID); err != nil {
			return err
		}
		return eventTx(ctx, tx, teamID, "", "", team.EventMember, "joined", s.now())
	})
	return m, created, err
}

// RemoveMember takes a member off the roster. Work addressed to the member
// must end first, so no job is left without its member; results of requests
// it sent are kept but no longer returned to it.
func (s *Store) RemoveMember(ctx context.Context, teamID, ref string) (team.Member, error) {
	var m team.Member
	err := s.tx(ctx, func(tx *sql.Tx) error {
		roster, err := membersTx(ctx, tx, teamID)
		if err != nil {
			return err
		}
		var ok bool
		if m, ok = FindMember(roster, ref); !ok {
			return ErrNotFound
		}
		if err = idleTx(ctx, tx, m); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE members SET removed_at=? WHERE team_id=? AND id=?`, stamp(s.now()), teamID, m.ID); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE teams SET revision=revision+1 WHERE id=?", teamID); err != nil {
			return err
		}
		return eventTx(ctx, tx, teamID, "", "", team.EventMember, "left", s.now())
	})
	m.Removed = err == nil
	return m, err
}

type MemberPatch struct {
	Profile         *string `json:"profile,omitempty"`
	Description     *string `json:"description,omitempty"`
	Role            *string `json:"role,omitempty"`
	Seat            *string `json:"seat,omitempty"`
	Slot            *string `json:"slot,omitempty"`
	Model           *string `json:"model,omitempty"`
	ReasoningEffort *string `json:"reasoningEffort,omitempty"`
	Permission      *string `json:"permission,omitempty"`
	ReplaceLead     bool    `json:"replaceLead,omitempty"`
}

func conflict(rev int64) error { return team.Invalid("revision_conflict: currentRevision=%d", rev) }

func (s *Store) UpdateMember(ctx context.Context, teamID, ref string, profile, desc *string) (team.Member, error) {
	t, err := teamTx(ctx, s.db, teamID)
	if err != nil {
		return team.Member{}, err
	}
	return s.PatchMember(ctx, teamID, ref, t.Revision, MemberPatch{Profile: profile, Description: desc})
}

func (s *Store) PatchMember(ctx context.Context, teamID, ref string, expected int64, patch MemberPatch) (team.Member, error) {
	var m team.Member
	profile, desc := patch.Profile, patch.Description
	err := s.tx(ctx, func(tx *sql.Tx) error {
		t, err := teamTx(ctx, tx, teamID)
		if err != nil {
			return err
		}
		if expected != t.Revision {
			return conflict(t.Revision)
		}
		roster, err := membersTx(ctx, tx, teamID)
		if err != nil {
			return err
		}
		var ok bool
		if m, ok = FindMember(roster, ref); !ok {
			return ErrNotFound
		}
		if desc != nil {
			if m.Description, err = description(*desc); err != nil {
				return err
			}
		}
		if profile != nil {
			p, err := team.Text("member profile", *profile, team.KeyChars)
			if err != nil {
				return err
			}
			if p != m.Profile {
				if err = idleTx(ctx, tx, m); err != nil {
					return err
				}
				m.Profile = p
			}
		}
		for dst, v := range map[*string]*string{&m.Role: patch.Role, &m.Seat: patch.Seat, &m.Slot: patch.Slot, &m.Permission: patch.Permission, &m.Model: patch.Model, &m.ReasoningEffort: patch.ReasoningEffort} {
			if v != nil {
				*dst = *v
			}
		}
		if err = validateMember(m); err != nil {
			return err
		}
		if patch.ReplaceLead && m.Seat != "lead" {
			return team.Invalid("replaceLead requires lead seat")
		}
		for _, other := range roster {
			if other.ID == m.ID {
				continue
			}
			if m.Slot != "" && other.Slot == m.Slot {
				return team.Invalid("duplicate slot")
			}
			if m.Seat == "lead" && other.Seat == "lead" {
				if !patch.ReplaceLead {
					return team.Invalid("lead exists")
				}
				if _, err = tx.ExecContext(ctx, "UPDATE members SET seat='worker' WHERE team_id=? AND id=?", teamID, other.ID); err != nil {
					return err
				}
			}
		}
		if _, err = tx.ExecContext(ctx, `UPDATE members SET profile=?,description=?,role=?,seat=?,slot=?,model=?,reasoning_effort=?,permission=? WHERE team_id=? AND id=?`, m.Profile, m.Description, m.Role, m.Seat, m.Slot, m.Model, m.ReasoningEffort, m.Permission, teamID, m.ID); err != nil {
			return err
		}
		if err = checkBudgetTx(ctx, tx, teamID); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE teams SET revision=revision+1 WHERE id=?", teamID); err != nil {
			return err
		}
		return eventTx(ctx, tx, teamID, "", "", team.EventMember, "updated", s.now())
	})
	return m, err
}

// idleTx fails while jobs addressed to the member, including receipts, are
// unfinished.
func idleTx(ctx context.Context, tx *sql.Tx, m team.Member) error {
	var pending int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM jobs WHERE team_id=? AND member_id=? AND status NOT IN ('completed','failed','cancelled')`, m.TeamID, m.ID).Scan(&pending); err != nil {
		return err
	}
	var active bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM run_members rm WHERE rm.team_id=? AND rm.member_id=? AND
 (EXISTS(SELECT 1 FROM task_runs tr WHERE tr.id=rm.run_id AND tr.status NOT IN ('completed','failed','cancelled','needs_reply'))
 OR EXISTS(SELECT 1 FROM request_scopes rs JOIN jobs j ON j.scope_id=rs.scope_id WHERE rs.run_id=rm.run_id AND j.status NOT IN ('completed','failed','cancelled'))))`, m.TeamID, m.ID).Scan(&active); err != nil {
		return err
	}
	if active && pending == 0 {
		pending = 1
	}
	if pending > 0 {
		return team.Invalid("%s has %d unfinished jobs; cancel them or wait for them to finish", m.Name, pending)
	}
	return nil
}
