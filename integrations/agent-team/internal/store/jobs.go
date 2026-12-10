package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/omengye/deerflow-acp/integrations/agent-team/internal/team"
)

const jobColumns = `seq,id,team_id,member_id,source_member_id,kind,root,parent_id,text,status,input,session_id,message_id,run_id,result,result_truncated,error,permission,decision,created_at,completed_at,retry_of,tools_used,scope_id,approval_version,profile`

type scanner interface{ Scan(...any) error }

func scanJob(row scanner) (team.Job, error) {
	var j team.Job
	var result, completed sql.NullString
	var created string
	var truncated, tools int
	err := row.Scan(&j.Seq, &j.ID, &j.TeamID, &j.MemberID, &j.SourceMemberID, &j.Kind, &j.Root, &j.ParentID, &j.Text, &j.Status, &j.Input, &j.SessionID, &j.MessageID, &j.RunID, &result, &truncated, &j.Error, &j.Permission, &j.Decision, &created, &completed, &j.RetryOf, &tools, &j.ScopeID, &j.ApprovalVersion, &j.Profile)
	j.ToolsUsed = tools != 0
	if errors.Is(err, sql.ErrNoRows) {
		return j, ErrNotFound
	}
	if err != nil {
		return j, err
	}
	if result.Valid {
		j.Result = &result.String
	}
	j.ResultTruncated = truncated != 0
	j.CreatedAt = parseTime(created)
	if completed.Valid {
		t := parseTime(completed.String)
		j.CompletedAt = &t
	}
	return j, nil
}

func jobTx(ctx context.Context, q querier, id string) (team.Job, error) {
	return scanJob(q.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM jobs WHERE id=?`, id))
}

func jobsTx(ctx context.Context, q querier, where string, args ...any) ([]team.Job, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+jobColumns+` FROM jobs WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []team.Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func (s *Store) Job(ctx context.Context, id string) (team.Job, error) { return jobTx(ctx, s.db, id) }

// FindJob accepts a full job ID or a unique prefix of at least 6 characters.
func (s *Store) FindJob(ctx context.Context, ref string) (team.Job, error) {
	if j, err := jobTx(ctx, s.db, ref); err == nil || !errors.Is(err, ErrNotFound) {
		return j, err
	}
	if len(ref) < 6 || len(ref) > 32 {
		return team.Job{}, ErrNotFound
	}
	found, err := jobsTx(ctx, s.db, `substr(id,1,?)=? LIMIT 2`, len(ref), ref)
	if err != nil {
		return team.Job{}, err
	}
	switch len(found) {
	case 0:
		return team.Job{}, ErrNotFound
	case 1:
		return found[0], nil
	}
	return team.Job{}, team.Invalid("job prefix %q is ambiguous", ref)
}

// Jobs lists a team's jobs in creation order.
func (s *Store) Jobs(ctx context.Context, teamID string) ([]team.Job, error) {
	return jobsTx(ctx, s.db, `team_id=? ORDER BY seq`, teamID)
}

// Unfinished lists every unfinished job across teams in creation order. The
// scheduler derives each member queue's head from this order.
func (s *Store) Unfinished(ctx context.Context) ([]team.Job, error) {
	return jobsTx(ctx, s.db, `status NOT IN ('completed','failed','cancelled') ORDER BY seq`)
}

type EnqueueRequest struct {
	TeamID         string
	Member         string // target member ID or name
	SourceMemberID string // empty when the user sends the request
	Text           string
	RequestKey     string
	SourceScope    string // immutable binding of a managed member tool process
	Access         string // user root only: review or edit
	Target         string
	WriteKey       string // canonical identity on the execution host
	Brief          team.ReviewBrief
}

// Enqueue adds a member request. The same source and key always yield the
// same job; a peer request made while its sender executes a team job
// continues that job's handoff chain.
func (s *Store) Enqueue(ctx context.Context, r EnqueueRequest) (team.Job, bool, error) {
	var out team.Job
	var created bool
	brief := ""
	if r.Brief != (team.ReviewBrief{}) {
		data, err := json.Marshal(r.Brief)
		if err != nil {
			return out, false, err
		}
		if r.Access == "" || len(data) > team.TaskChars {
			return out, false, team.Invalid("review materials must fit the task brief")
		}
		brief = string(data)
	}
	if r.Access != "" && r.Access != "review" && r.Access != "edit" {
		return out, false, team.Invalid("unknown task access")
	}
	if (r.Target != "" || r.WriteKey != "") && r.Access != "edit" || r.Access == "edit" && (r.WriteKey == "" || r.Target == "") || r.SourceMemberID != "" && r.Access != "" {
		return out, false, team.Invalid("only the user can grant edit access to one named artifact")
	}
	text, err := team.Text("task text", r.Text, team.TaskChars)
	if err != nil {
		return out, false, err
	}
	key, err := team.Text("request id", r.RequestKey, team.KeyChars)
	if err != nil {
		return out, false, err
	}
	err = s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := teamTx(ctx, tx, r.TeamID); err != nil {
			return err
		}
		members, err := membersTx(ctx, tx, r.TeamID)
		if err != nil {
			return err
		}
		target, ok := FindMember(members, r.Member)
		if !ok {
			return team.Invalid("member %q is not in this team", r.Member)
		}
		sourceKey := "user"
		if r.SourceMemberID != "" {
			if _, ok := FindMember(members, r.SourceMemberID); !ok {
				return team.Invalid("only team members can send peer requests")
			}
			if target.ID == r.SourceMemberID {
				return team.Invalid("choose another member; a member cannot send a request to itself")
			}
			sourceKey = r.SourceMemberID
			if r.SourceScope != "" {
				sourceKey = team.Identity(sourceKey, r.SourceScope)
			}
		}
		id := team.Identity(r.TeamID, sourceKey, key)
		intent := fingerprint(target.ID, text)
		if r.Access != "" {
			intent = team.Identity(intent, r.Access, r.Target, r.WriteKey)
			if brief != "" {
				intent = team.Identity(intent, brief)
			}
		}
		if existing, err := jobTx(ctx, tx, id); err == nil {
			if existing.Text != text || existing.MemberID != target.ID {
				return team.Invalid("request id already used for another request")
			}
			if r.SourceMemberID == "" {
				var saved string
				if existing.ScopeID != "" {
					if err := tx.QueryRowContext(ctx, `SELECT submission FROM task_policies WHERE root=?`, existing.Root).Scan(&saved); err != nil {
						return err
					}
				}
				if existing.ScopeID == "" && r.Access != "" || existing.ScopeID != "" && intent != saved {
					return team.Invalid("request id already used with different task permissions")
				}
			}
			out = existing
			return nil
		} else if !errors.Is(err, ErrNotFound) {
			return err
		}
		if gone, ok, err := tombstoneTx(ctx, tx, id); err != nil {
			return err
		} else if ok {
			if gone.fingerprint != intent {
				return team.Invalid("request id already used for another request")
			}
			out = team.Job{ID: id, TeamID: r.TeamID, MemberID: gone.memberID, SourceMemberID: r.SourceMemberID, Kind: team.KindRequest, Root: gone.root, Text: text, Status: gone.status}
			return nil
		}
		root, parent := id, ""
		scope := ""
		if r.Access != "" {
			scope = id
		}
		if r.SourceMemberID != "" {
			// Only the sender's executing head job is a parent; a later queued
			// job of the sender never changes attribution.
			head, err := jobsTx(ctx, tx, `team_id=? AND member_id=? AND status NOT IN ('completed','failed','cancelled') ORDER BY seq LIMIT 1`, r.TeamID, r.SourceMemberID)
			if err != nil {
				return err
			}
			if len(head) == 1 && (head[0].Status == team.StatusSubmitting || head[0].Status == team.StatusRunning) {
				root, parent = head[0].Root, head[0].ID
				if head[0].ScopeID != r.SourceScope {
					return team.Invalid("team tool belongs to another request")
				}
				policy, err := policyTx(ctx, tx, root)
				if err != nil {
					return err
				}
				if policy.Cancelling {
					return team.Invalid("task cancellation has started")
				}
				if head[0].ScopeID != "" {
					scope = id
				}
			} else if r.SourceScope != "" || len(head) != 0 && head[0].Status == team.StatusCancelling {
				return team.Invalid("the delegating turn is no longer running")
			}
		}
		if r.SourceMemberID != "" {
			// Retries are the user's decision and do not use the chain.
			var chain, pending int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM jobs WHERE team_id=? AND root=? AND kind='request' AND retry_of=''`, r.TeamID, root).Scan(&chain); err != nil {
				return err
			}
			if chain >= team.MaxChainRequests {
				return team.Invalid("handoff chain limit reached (%d requests); finish with your own answer instead", team.MaxChainRequests)
			}
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM jobs WHERE team_id=? AND kind='request' AND source_member_id<>'' AND status NOT IN ('completed','failed','cancelled')`, r.TeamID).Scan(&pending); err != nil {
				return err
			}
			if pending >= team.MaxPendingFromPeers {
				return team.Invalid("the team already has %d unfinished member requests; wait for their results before delegating more", pending)
			}
		}
		now := s.now()
		if _, err := tx.ExecContext(ctx, `INSERT INTO jobs(id,team_id,member_id,source_member_id,kind,root,parent_id,text,status,created_at,scope_id,profile) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
			id, r.TeamID, target.ID, r.SourceMemberID, team.KindRequest, root, parent, text, team.StatusQueued, stamp(now), scope, target.Profile); err != nil {
			return err
		}
		if r.Access != "" {
			if err := reserveArtifact(ctx, tx, root, r.WriteKey); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO task_policies(root,access,target,write_key,submission,brief) VALUES(?,?,?,?,?,?)`, root, r.Access, r.Target, r.WriteKey, intent, brief); err != nil {
				return fmt.Errorf("reserve task artifact: %w", err)
			}
		}
		if err := addMessageTx(ctx, tx, r.TeamID, team.Message{JobID: id, MemberID: target.ID, SourceMemberID: r.SourceMemberID, Kind: team.KindRequest, Text: text}, s.now()); err != nil {
			return err
		}
		if err := eventTx(ctx, tx, r.TeamID, root, id, team.EventJob, team.StatusQueued, now); err != nil {
			return err
		}
		out, err = jobTx(ctx, tx, id)
		created = true
		return err
	})
	return out, created, err
}

// fingerprint identifies what a request asked, to tell a retry from key reuse.
func fingerprint(memberID, text string) string { return team.Identity(memberID, text) }

type tombstone struct{ memberID, root, fingerprint, status string }

func tombstoneTx(ctx context.Context, q querier, id string) (tombstone, bool, error) {
	var t tombstone
	err := q.QueryRowContext(ctx, `SELECT member_id,root,fingerprint,status FROM tombstones WHERE id=?`, id).Scan(&t.memberID, &t.root, &t.fingerprint, &t.status)
	if errors.Is(err, sql.ErrNoRows) {
		return t, false, nil
	}
	return t, err == nil, err
}

// eventTx appends to the change feed in the transaction that made the change.
func eventTx(ctx context.Context, tx *sql.Tx, teamID, root, jobID, kind, status string, now time.Time) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO events(team_id,root,job_id,kind,status,created_at) VALUES(?,?,?,?,?,?)`, teamID, root, jobID, kind, status, stamp(now))
	return err
}

// addMessageTx appends to the shared record and keeps only the newest
// messages; each job keeps its own bounded result independently.
func addMessageTx(ctx context.Context, tx *sql.Tx, teamID string, m team.Message, now time.Time) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO messages(team_id,job_id,member_id,source_member_id,kind,text,created_at) VALUES(?,?,?,?,?,?,?)`,
		teamID, m.JobID, m.MemberID, m.SourceMemberID, m.Kind, m.Text, stamp(now)); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE team_id=? AND seq NOT IN (SELECT seq FROM messages WHERE team_id=? ORDER BY seq DESC LIMIT ?)`, teamID, teamID, team.MaxRetainedMessages)
	return err
}

// Messages returns the retained shared record, oldest first.
func (s *Store) Messages(ctx context.Context, teamID string) ([]team.Message, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT job_id,member_id,source_member_id,kind,text FROM messages WHERE team_id=? ORDER BY seq`, teamID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []team.Message
	for rows.Next() {
		var m team.Message
		if err = rows.Scan(&m.JobID, &m.MemberID, &m.SourceMemberID, &m.Kind, &m.Text); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
