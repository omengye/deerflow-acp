package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

const entryColumns = `id,kind,title,content,status,revision,created_by,updated_by,created_at,updated_at,source_member_id,source_job_id,publish_stamp,update_stamp`

type storedEntry struct {
	team.StateEntry
	publishStamp, updateStamp string
}

func scanEntry(row scanner) (storedEntry, error) {
	var e storedEntry
	var created, updated string
	err := row.Scan(&e.ID, &e.Kind, &e.Title, &e.Content, &e.Status, &e.Revision, &e.CreatedBy, &e.UpdatedBy, &created, &updated, &e.Source.MemberID, &e.Source.JobID, &e.publishStamp, &e.updateStamp)
	if errors.Is(err, sql.ErrNoRows) {
		return e, ErrNotFound
	}
	e.CreatedAt, e.UpdatedAt = parseTime(created), parseTime(updated)
	return e, err
}

func entriesTx(ctx context.Context, q querier, teamID string) ([]team.StateEntry, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+entryColumns+` FROM state_entries WHERE team_id=? ORDER BY seq`, teamID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []team.StateEntry
	for rows.Next() {
		e, err := scanEntry(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e.StateEntry)
	}
	return out, rows.Err()
}

// StateEntries returns every entry, archived ones included.
func (s *Store) StateEntries(ctx context.Context, teamID string) ([]team.StateEntry, error) {
	return entriesTx(ctx, s.db, teamID)
}

func validKind(kind string) bool { return slices.Contains(team.StateKinds, kind) }

// sourceTx stamps the editor's conversation and, while it executes a team
// request, that request.
func sourceTx(ctx context.Context, q querier, teamID, memberID string) (team.Source, error) {
	head, err := jobsTx(ctx, q, `team_id=? AND member_id=? AND status NOT IN ('completed','failed','cancelled') ORDER BY seq LIMIT 1`, teamID, memberID)
	if err != nil {
		return team.Source{}, err
	}
	src := team.Source{MemberID: memberID}
	if len(head) == 1 && (head[0].Status == team.StatusSubmitting || head[0].Status == team.StatusRunning) {
		src.JobID = head[0].ID
	}
	return src, nil
}

func checkBudgetTx(ctx context.Context, tx *sql.Tx, teamID string) error {
	t, err := teamTx(ctx, tx, teamID)
	if err != nil {
		return err
	}
	members, err := membersTx(ctx, tx, teamID)
	if err != nil {
		return err
	}
	entries, err := entriesTx(ctx, tx, teamID)
	if err != nil {
		return err
	}
	return team.CheckStateBudget(t, members, entries)
}

type StateResult struct {
	TeamID   string          `json:"teamId"`
	Revision int64           `json:"revision"`
	Updated  *bool           `json:"updated,omitempty"`
	Conflict *bool           `json:"conflict,omitempty"`
	Entry    team.StateEntry `json:"entry"`
}

// Publish adds a member-authored entry. The member and request key identify
// it, so a retry returns the entry, even after later updates.
func (s *Store) Publish(ctx context.Context, teamID, memberID, requestKey, kind, title, content string) (StateResult, error) {
	var out StateResult
	key, err := team.Text("request_id", requestKey, team.KeyChars)
	if err != nil {
		return out, err
	}
	if !validKind(kind) {
		return out, team.Invalid("kind must be one of %v", team.StateKinds)
	}
	if title, err = team.Text("title", title, team.TitleChars); err != nil {
		return out, err
	}
	if content, err = team.Text("content", content, team.ContentChars); err != nil {
		return out, err
	}
	id := team.Identity(teamID, memberID, key)
	publish := team.Identity(kind, title, content)
	err = s.tx(ctx, func(tx *sql.Tx) error {
		existing, err := scanEntry(tx.QueryRowContext(ctx, `SELECT `+entryColumns+` FROM state_entries WHERE team_id=? AND id=?`, teamID, id))
		if err == nil {
			if existing.publishStamp != publish {
				return team.Invalid("request_id already used for another publication")
			}
			t, err := teamTx(ctx, tx, teamID)
			out = StateResult{TeamID: teamID, Revision: t.StateRevision, Entry: existing.StateEntry}
			return err
		} else if !errors.Is(err, ErrNotFound) {
			return err
		}
		var count int
		if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM state_entries WHERE team_id=?`, teamID).Scan(&count); err != nil {
			return err
		}
		if count >= team.MaxStateEntries {
			return team.Invalid("team public state limit reached (%d entries, archived included); update or reuse an entry", team.MaxStateEntries)
		}
		src, err := sourceTx(ctx, tx, teamID, memberID)
		if err != nil {
			return err
		}
		now := stamp(s.now())
		if _, err = tx.ExecContext(ctx, `INSERT INTO state_entries(team_id,id,seq,kind,title,content,status,revision,created_by,updated_by,created_at,updated_at,source_member_id,source_job_id,publish_stamp) VALUES(?,?,?,?,?,?,?,1,?,?,?,?,?,?,?)`,
			teamID, id, count, kind, title, content, team.EntryActive, memberID, memberID, now, now, src.MemberID, src.JobID, publish); err != nil {
			return err
		}
		return s.bumpTx(ctx, tx, teamID, id, &out)
	})
	return out, err
}

// Update replaces an entry when expectedRevision is current. A stale writer
// gets the current entry with conflict=true and must reconcile; an identical
// retry of the latest update succeeds without a new revision.
func (s *Store) Update(ctx context.Context, teamID, memberID, entryID string, expectedRevision int64, title, content, status string) (StateResult, error) {
	var out StateResult
	var err error
	if expectedRevision < 1 || (status != team.EntryActive && status != team.EntryArchived) {
		return out, team.Invalid("expected_revision must be positive and status active or archived")
	}
	if title, err = team.Text("title", title, team.TitleChars); err != nil {
		return out, err
	}
	if content, err = team.Text("content", content, team.ContentChars); err != nil {
		return out, err
	}
	update := team.Identity(memberID, strconv.FormatInt(expectedRevision, 10), title, content, status)
	yes, no := true, false
	err = s.tx(ctx, func(tx *sql.Tx) error {
		e, err := scanEntry(tx.QueryRowContext(ctx, `SELECT `+entryColumns+` FROM state_entries WHERE team_id=? AND id=?`, teamID, entryID))
		if errors.Is(err, ErrNotFound) {
			return team.Invalid("public state entry %s is unavailable", entryID)
		} else if err != nil {
			return err
		}
		t, err := teamTx(ctx, tx, teamID)
		if err != nil {
			return err
		}
		if e.updateStamp == update {
			out = StateResult{TeamID: teamID, Revision: t.StateRevision, Updated: &yes, Conflict: &no, Entry: e.StateEntry}
			return nil
		}
		if e.Revision != expectedRevision {
			out = StateResult{TeamID: teamID, Revision: t.StateRevision, Updated: &no, Conflict: &yes, Entry: e.StateEntry}
			return nil
		}
		src, err := sourceTx(ctx, tx, teamID, memberID)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE state_entries SET title=?,content=?,status=?,revision=?,updated_by=?,updated_at=?,source_member_id=?,source_job_id=?,update_stamp=? WHERE team_id=? AND id=?`,
			title, content, status, expectedRevision+1, memberID, stamp(s.now()), src.MemberID, src.JobID, update, teamID, entryID); err != nil {
			return err
		}
		out.Updated, out.Conflict = &yes, &no
		return s.bumpTx(ctx, tx, teamID, entryID, &out)
	})
	return out, err
}

func (s *Store) bumpTx(ctx context.Context, tx *sql.Tx, teamID, entryID string, out *StateResult) error {
	if _, err := tx.ExecContext(ctx, `UPDATE teams SET state_revision=state_revision+1 WHERE id=?`, teamID); err != nil {
		return err
	}
	// The budget covers the complete shared context; exceeding it rolls back.
	if err := checkBudgetTx(ctx, tx, teamID); err != nil {
		return err
	}
	t, err := teamTx(ctx, tx, teamID)
	if err != nil {
		return err
	}
	e, err := scanEntry(tx.QueryRowContext(ctx, `SELECT `+entryColumns+` FROM state_entries WHERE team_id=? AND id=?`, teamID, entryID))
	out.TeamID, out.Revision, out.Entry = teamID, t.StateRevision, e.StateEntry
	return err
}

// Snapshot gathers what a member sees as the shared context.
func (s *Store) Snapshot(ctx context.Context, teamID string) (team.Team, []team.Member, []team.StateEntry, []team.Message, error) {
	t, err := teamTx(ctx, s.db, teamID)
	if err != nil {
		return t, nil, nil, nil, err
	}
	members, err := membersTx(ctx, s.db, teamID)
	if err != nil {
		return t, nil, nil, nil, err
	}
	entries, err := entriesTx(ctx, s.db, teamID)
	if err != nil {
		return t, nil, nil, nil, err
	}
	messages, err := s.Messages(ctx, teamID)
	return t, members, entries, messages, err
}
