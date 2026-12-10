package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

type NewMember struct {
	Name        string
	Profile     string
	Description string
}

// CreateTeam is idempotent by request key: a retry returns the same team, and
// reusing a key for a different team is rejected.
func (s *Store) CreateTeam(ctx context.Context, requestKey, name, goal string, members []NewMember) (team.Team, error) {
	var out team.Team
	key, err := team.Text("request id", requestKey, team.KeyChars)
	if err != nil {
		return out, err
	}
	if name, err = team.Text("team name", name, team.NameChars); err != nil {
		return out, err
	}
	if goal, err = team.Text("team goal", goal, team.GoalChars); err != nil {
		return out, err
	}
	if len(members) < team.MinMembers || len(members) > team.MaxMembers {
		return out, team.Invalid("choose %d to %d members", team.MinMembers, team.MaxMembers)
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
	err = s.tx(ctx, func(tx *sql.Tx) error {
		existing, err := teamTx(ctx, tx, id)
		if err == nil {
			roster, err := membersTx(ctx, tx, id)
			if err != nil {
				return err
			}
			if existing.Name != name || existing.Goal != goal || !sameRoster(roster, clean) {
				return team.Invalid("request id already used for another team")
			}
			out = existing
			return nil
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		now := s.now()
		if _, err = tx.ExecContext(ctx, `INSERT INTO teams(id,name,goal,created_at) VALUES(?,?,?,?)`, id, name, goal, stamp(now)); err != nil {
			return err
		}
		for i, m := range clean {
			if _, err = tx.ExecContext(ctx, `INSERT INTO members(team_id,id,seq,name,profile,description) VALUES(?,?,?,?,?,?)`, id, m.ID, i, m.Name, m.Profile, m.Description); err != nil {
				return err
			}
		}
		out = team.Team{ID: id, Name: name, Goal: goal, CreatedAt: now}
		return nil
	})
	return out, err
}

// newMember validates a member. Its ID follows from the team and the folded
// name, so a member removed and added again keeps its history.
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
	return team.Member{TeamID: teamID, ID: team.Identity(teamID, "member", strings.ToLower(n)), Name: n, Profile: p, Description: desc}, nil
}

func description(d string) (string, error) {
	d = strings.TrimSpace(d)
	if len(d) > 500 {
		return "", team.Invalid("member description is longer than 500 bytes")
	}
	return d, nil
}

func sameRoster(a, b []team.Member) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID || a[i].Name != b[i].Name || a[i].Profile != b[i].Profile || a[i].Description != b[i].Description {
			return false
		}
	}
	return true
}

func teamTx(ctx context.Context, q querier, id string) (team.Team, error) {
	var t team.Team
	var created string
	err := q.QueryRowContext(ctx, `SELECT id,name,goal,state_revision,created_at FROM teams WHERE id=?`, id).Scan(&t.ID, &t.Name, &t.Goal, &t.StateRevision, &created)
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
	rows, err := q.QueryContext(ctx, `SELECT team_id,id,name,profile,description,session_id,removed_at FROM members WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []team.Member
	for rows.Next() {
		var m team.Member
		var removed string
		if err = rows.Scan(&m.TeamID, &m.ID, &m.Name, &m.Profile, &m.Description, &m.SessionID, &removed); err != nil {
			return nil, err
		}
		m.Removed = removed != ""
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) Team(ctx context.Context, id string) (team.Team, error) {
	return teamTx(ctx, s.db, id)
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
	rows, err := s.db.QueryContext(ctx, `SELECT id,name,goal,state_revision,created_at FROM teams ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []team.Team
	for rows.Next() {
		var t team.Team
		var created string
		if err = rows.Scan(&t.ID, &t.Name, &t.Goal, &t.StateRevision, &created); err != nil {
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

// MemberProfiles maps team/member IDs to profile names for scheduling.
func (s *Store) MemberProfiles(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT team_id,id,profile FROM members`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var t, id, p string
		if err = rows.Scan(&t, &id, &p); err != nil {
			return nil, err
		}
		out[t+"/"+id] = p
	}
	return out, rows.Err()
}

// SetMemberSession records the member's DeerFlow session.
func (s *Store) SetMemberSession(ctx context.Context, teamID, memberID, sessionID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE members SET session_id=? WHERE team_id=? AND id=?`, sessionID, teamID, memberID)
	return err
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
// the same name in a new conversation. Repeating an identical addition
// returns the member unchanged.
func (s *Store) AddMember(ctx context.Context, teamID string, nm NewMember) (team.Member, bool, error) {
	m, err := newMember(teamID, nm)
	if err != nil {
		return m, false, err
	}
	created := false
	err = s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := teamTx(ctx, tx, teamID); err != nil {
			return err
		}
		roster, err := membersTx(ctx, tx, teamID)
		if err != nil {
			return err
		}
		if cur, ok := FindMember(roster, m.Name); ok {
			if cur.Profile != m.Profile || cur.Description != m.Description {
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
		// A returning member starts a new conversation: its old session may
		// belong to another daemon and holds context it was removed from.
		if _, err = tx.ExecContext(ctx, `INSERT INTO members(team_id,id,seq,name,profile,description) VALUES(?,?,?,?,?,?)
			ON CONFLICT(team_id,id) DO UPDATE SET seq=excluded.seq,name=excluded.name,profile=excluded.profile,description=excluded.description,session_id='',removed_at=''`,
			teamID, m.ID, seq, m.Name, m.Profile, m.Description); err != nil {
			return err
		}
		created = true
		if err = checkBudgetTx(ctx, tx, teamID); err != nil {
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
		if len(roster) <= team.MinMembers {
			return team.Invalid("a team needs at least %d members", team.MinMembers)
		}
		if err = idleTx(ctx, tx, m); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE members SET removed_at=?,session_id='' WHERE team_id=? AND id=?`, stamp(s.now()), teamID, m.ID); err != nil {
			return err
		}
		return eventTx(ctx, tx, teamID, "", "", team.EventMember, "left", s.now())
	})
	m.Removed, m.SessionID = err == nil, ""
	return m, err
}

// UpdateMember changes a member's description, which applies from its next
// job, or its profile. A new profile is another daemon, so the member must
// be idle and starts a new conversation there.
func (s *Store) UpdateMember(ctx context.Context, teamID, ref string, profile, desc *string) (team.Member, error) {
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
				m.Profile, m.SessionID = p, ""
			}
		}
		if _, err = tx.ExecContext(ctx, `UPDATE members SET profile=?,description=?,session_id=? WHERE team_id=? AND id=?`, m.Profile, m.Description, m.SessionID, teamID, m.ID); err != nil {
			return err
		}
		if err = checkBudgetTx(ctx, tx, teamID); err != nil {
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
	if pending > 0 {
		return team.Invalid("%s has %d unfinished jobs; cancel them or wait for them to finish", m.Name, pending)
	}
	return nil
}
