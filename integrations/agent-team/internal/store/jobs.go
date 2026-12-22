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

const jobColumns = `seq,id,team_id,member_id,source_member_id,kind,root,parent_id,text,status,input,session_id,message_id,run_id,result,result_truncated,error,permission,decision,created_at,completed_at,tools_used,scope_id,approval_version,profile,timeout_minutes,timed_out,tool_mode,tool_key`

type scanner interface{ Scan(...any) error }

func scanJob(row scanner) (team.Job, error) {
	var j team.Job
	var result, completed sql.NullString
	var created string
	var truncated, tools, timedOut int
	err := row.Scan(&j.Seq, &j.ID, &j.TeamID, &j.MemberID, &j.SourceMemberID, &j.Kind, &j.Root, &j.ParentID, &j.Text, &j.Status, &j.Input, &j.SessionID, &j.MessageID, &j.RunID, &result, &truncated, &j.Error, &j.Permission, &j.Decision, &created, &completed, &tools, &j.ScopeID, &j.ApprovalVersion, &j.Profile, &j.TimeoutMinutes, &timedOut, &j.ToolMode, &j.ToolKey)
	j.ToolsUsed, j.TimedOut = tools != 0, timedOut != 0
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
	VerifiedRevision               int64
	Input                          RunInput
	RunID, Kind, Purpose, Artifact string
	Attempt                        int
	TeamID                         string
	Member                         string // target member ID or name
	SourceMemberID                 string // empty when the user sends the request
	Text                           string
	RequestKey                     string
	SourceScope                    string // immutable binding of a member's team tool process
	Access                         string // user requests only: review or edit
	Target                         string
	WriteKey                       string // canonical identity on the execution host
	Brief                          team.ReviewBrief
	TimeoutMinutes                 int // peer requests only: 0 uses the coordinator's default
}

// Enqueue adds a member request. A user request starts a task with its own
// access policy; a peer request continues the handoff chain of the task its
// sender is executing. Each request runs in a new isolated conversation.
// The same source and key always yield the same job.
func (s *Store) Enqueue(ctx context.Context, r EnqueueRequest) (team.Job, bool, error) {
	var job team.Job
	var created bool
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var err error
		job, created, err = s.enqueueTx(ctx, tx, r)
		return err
	})
	return job, created, err
}

func (s *Store) enqueueTx(ctx context.Context, tx *sql.Tx, r EnqueueRequest) (team.Job, bool, error) {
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
	if r.SourceMemberID == "" && r.Access != "review" && r.Access != "edit" {
		return out, false, team.Invalid("choose review or edit access for the task")
	}
	if r.SourceMemberID != "" && r.SourceScope == "" {
		return out, false, team.Invalid("peer requests must come from a task conversation")
	}
	if r.TimeoutMinutes < 0 || r.TimeoutMinutes > team.MaxHandoffMinutes || r.TimeoutMinutes > 0 && r.SourceMemberID == "" {
		return out, false, team.Invalid("a peer request timeout is 1 to %d minutes", team.MaxHandoffMinutes)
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
	err = func() error {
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
			sourceKey = team.Identity(r.SourceMemberID, r.SourceScope)
		}
		id := team.Identity(r.TeamID, sourceKey, key)
		intent := fingerprint(target.ID, text)
		if r.SourceMemberID == "" {
			intent = team.Identity(intent, r.Access, r.Target, r.WriteKey, encode(r.Input))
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
				err := tx.QueryRowContext(ctx, `SELECT submission FROM task_policies WHERE root=?`, existing.Root).Scan(&saved)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
				if intent != saved {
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
		if r.VerifiedRevision > 0 {
			t, err := teamTx(ctx, tx, r.TeamID)
			if err != nil {
				return err
			}
			if t.Revision != r.VerifiedRevision {
				return conflict(t.Revision)
			}
		}
		// Every request owns a new conversation, named by its own ID.
		root, parent, scope := id, "", id
		if r.SourceMemberID != "" {
			// Only the job executing in the sender's conversation is a parent;
			// a later queued job there never changes attribution.
			head, err := scopeHeadTx(ctx, tx, r.TeamID, r.SourceMemberID, r.SourceScope)
			if err != nil {
				return err
			}
			if len(head) == 1 && (head[0].Status == team.StatusSubmitting || head[0].Status == team.StatusRunning) {
				root, parent = head[0].Root, head[0].ID
				run, err := runForRoot(ctx, tx, root)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
				if len(run.Members) > 0 {
					return team.Invalid("成员调度由团队协调器统一处理，请直接返回本轮结果")
				}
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
			} else {
				return team.Invalid("the delegating turn is no longer running")
			}
			var chain, pending int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM jobs WHERE team_id=? AND root=? AND kind='request'`, r.TeamID, root).Scan(&chain); err != nil {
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
		var clock any
		if r.SourceMemberID != "" {
			clock = handoffClock(now, r.TimeoutMinutes)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO jobs(id,team_id,member_id,source_member_id,kind,root,parent_id,text,status,created_at,scope_id,profile,timeout_minutes,handoff_clock_ns) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			id, r.TeamID, target.ID, r.SourceMemberID, team.KindRequest, root, parent, text, team.StatusQueued, stamp(now), scope, target.Profile, r.TimeoutMinutes, clock); err != nil {
			return err
		}
		if r.SourceMemberID == "" {
			if err := reserveArtifact(ctx, tx, root, r.WriteKey); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO task_policies(root,access,target,write_key,submission,brief) VALUES(?,?,?,?,?,?)`, root, r.Access, r.Target, r.WriteKey, intent, brief); err != nil {
				return fmt.Errorf("reserve task artifact: %w", err)
			}
		}
		if err := addScope(ctx, tx, r, members, target, id, root); err != nil {
			return err
		}
		if err := eventTx(ctx, tx, r.TeamID, root, id, team.EventJob, team.StatusQueued, now); err != nil {
			return err
		}
		out, err = jobTx(ctx, tx, id)
		created = true
		return err
	}()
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
