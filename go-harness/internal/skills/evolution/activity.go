package evolution

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/skills"
)

// Activity is a single current-policy change. The job exists before a candidate
// does and keeps its identity across automatic retries and publication.
type Activity struct {
	ID            string              `json:"id"`
	Target        harness.SkillTarget `json:"target"`
	Phase         string              `json:"phase"`
	Create        bool                `json:"create"`
	Summary       string              `json:"summary"`
	UpdatedAt     time.Time           `json:"updated_at"`
	StateVersion  int64               `json:"state_version"`
	CurrentExists bool                `json:"current_exists"`
	CanCancel     bool                `json:"can_cancel"`
	ErrorCode     string              `json:"error_code,omitempty"`
	Security      string              `json:"security,omitempty"`
	Diff          string              `json:"diff,omitempty"`
}

type ActivityPage struct {
	Items []Activity `json:"items"`
	Next  string     `json:"next_cursor,omitempty"`
}

// The same projection drives the list, status filters, and detail. Filter in
// SQLite before pagination so a page of successes cannot hide a failure.
const currentGenerationPolicy = `json_extract(CAST(payload AS TEXT),'$.publication_policy')='security_only'`

const activityRows = `SELECT g.job_id, g.source_key, g.name,
 COALESCE(NULLIF(` + proposalTimeOrder + `,''),rtrim(g.created_at,'Z')) AS updated,
 CASE
    WHEN p.status='published' THEN 'published'
    WHEN p.status='stale' THEN 'superseded'
    WHEN p.status='rejected' OR j.state='cancelled' THEN 'cancelled'
    WHEN p.status='failed' AND json_extract(CAST(p.payload AS TEXT),'$.evaluation.security')='failed' THEN 'rejected'
    WHEN p.status='failed' THEN 'failed'
    WHEN j.state='retry' THEN 'retrying'
    WHEN j.state='waiting' THEN 'waiting'
    WHEN p.status='publishing' THEN 'publishing'
    WHEN j.state='failed' THEN 'failed'
    WHEN p.status='pending_review' THEN 'publishing'
    WHEN p.status='validating' THEN 'reviewing'
    WHEN j.state='completed' THEN 'failed'
    ELSE 'generating'
 END AS phase
 FROM (SELECT * FROM df_skill_generation_inputs WHERE ` + currentGenerationPolicy + `) g
 JOIN df_skill_maintenance_jobs j ON j.id=g.job_id
 LEFT JOIN df_skill_proposals p ON p.id=g.proposal_id
 WHERE (g.proposal_id='' OR (
    json_extract(CAST(p.payload AS TEXT),'$.publication_policy')='security_only'
    AND NOT EXISTS(SELECT 1 FROM df_evolution_retired_proposals r WHERE r.proposal_id=p.id)))`

type activityKey struct{ id, updated, phase string }

func (s *Service) QueryActivity(ctx context.Context, q harness.SkillQuery) (ActivityPage, error) {
	return s.activity(ctx, q, "")
}

func (s *Service) ActivityDetail(ctx context.Context, id string) (Activity, error) {
	if !strings.HasPrefix(id, "smj_") || !bounded(id, 128) {
		return Activity{}, invalid("invalid skill job")
	}
	page, err := s.activity(ctx, harness.SkillQuery{Limit: 1}, id)
	if err != nil {
		return Activity{}, err
	}
	if len(page.Items) != 1 {
		return Activity{}, harness.ErrNotFound
	}
	return page.Items[0], nil
}

func (s *Service) activity(ctx context.Context, q harness.SkillQuery, id string) (ActivityPage, error) {
	page := ActivityPage{Items: []Activity{}}
	if !bounded(q.NameContains, 128) || (q.Name != "" && q.NameContains != "") || q.NeedsAttention != nil {
		return page, invalid("invalid skill activity search")
	}
	status, search := q.Status, strings.ToLower(strings.TrimSpace(q.NameContains))
	q.Status, q.NameContains = "", ""
	// querySources binds the current authorized sources, exact name and query kind.
	kind := "skill-activity-v1/" + encodedHash([]string{status, search})
	allowed, where, args, cursor, err := s.querySources(q, kind)
	if err != nil {
		return page, err
	}
	switch status {
	case "":
	case "active":
		where += " AND phase IN ('generating','reviewing','publishing','retrying','waiting')"
	case "published":
		where += " AND phase='published'"
	case "unpublished":
		where += " AND phase IN ('rejected','failed','superseded','cancelled')"
	default:
		return page, invalid("invalid skill activity status")
	}
	if search != "" {
		where += " AND instr(lower(name),?)>0"
		args = append(args, search)
	}
	if id != "" {
		where += " AND job_id=?"
		args = append(args, id)
	}
	if q.Cursor != "" {
		if !validPageTime(cursor.Time) || cursor.Time == "" || !strings.HasPrefix(cursor.Key, "smj_") {
			return page, invalid("invalid activity cursor")
		}
		where += " AND (updated<? OR (updated=? AND job_id>?))"
		args = append(args, cursor.Time, cursor.Time, cursor.Key)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return page, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT job_id,updated,phase FROM (`+activityRows+`) WHERE `+where+` ORDER BY updated DESC,job_id LIMIT ?`, append(args, q.Limit+1)...)
	if err != nil {
		return page, err
	}
	var keys []activityKey
	for rows.Next() {
		var key activityKey
		if err = rows.Scan(&key.id, &key.updated, &key.phase); err != nil {
			rows.Close()
			return page, err
		}
		keys = append(keys, key)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return page, err
	}
	if err = rows.Close(); err != nil {
		return page, err
	}
	for _, key := range keys {
		if len(page.Items) == q.Limit {
			page.Next = encodeCursor(cursor)
			break
		}
		item, err := readActivity(ctx, tx, allowed, key, id != "")
		if err != nil {
			return page, err
		}
		page.Items = append(page.Items, item)
		cursor.Time, cursor.Key = key.updated, key.id
	}
	return page, tx.Commit()
}

func readActivity(ctx context.Context, tx *sql.Tx, allowed map[string]harness.SkillTarget, key activityKey, detail bool) (Activity, error) {
	r, err := readGeneration(ctx, tx, key.id)
	if err != nil {
		return Activity{}, err
	}
	if !checkTarget(allowed, r.input.Target) || r.input.PublicationPolicy != harness.SkillPublicationSecurityOnly {
		return Activity{}, harness.ErrPermissionDenied
	}
	updated, err := time.Parse(time.RFC3339Nano, key.updated+"Z")
	if err != nil {
		return Activity{}, err
	}
	item := Activity{ID: key.id, Target: r.input.Target, Phase: key.phase, Create: !r.input.Request.Base.Exists,
		Summary: r.reason, UpdatedAt: updated, StateVersion: r.job.StateVersion, ErrorCode: r.job.ErrorCode}
	// Only the expanded detail offers a link to the current installation.
	if detail {
		h, err := skills.ReadPublicationHead(ctx, tx, item.Target.SourceIdentity, item.Target.Name)
		if err != nil {
			return Activity{}, err
		}
		item.CurrentExists = h.Exists
	}
	if item.Summary == "" {
		item.Summary = r.input.Request.Reason
	}
	switch r.job.State {
	case "queued", "running", "waiting", "retry":
		item.CanCancel = true
	}
	if r.proposal == "" {
		return item, nil
	}
	p, err := readProposal(ctx, tx, r.proposal)
	if err != nil {
		return Activity{}, err
	}
	if p.Target != r.input.Target || p.GenerationJobID != key.id || p.PublicationPolicy != harness.SkillPublicationSecurityOnly || p.CandidateVersion != r.candidate {
		return Activity{}, harness.ErrSkillConflict
	}
	item.CanCancel = item.CanCancel && p.Approval == nil && (p.Status == "validating" || p.Status == "pending_review")
	item.Security = p.Evaluation.Security
	if p.PublicationError != "" {
		item.ErrorCode = p.PublicationError
	}
	if detail && !p.ContentExpired {
		item.Diff = p.Diff
	}
	return item, nil
}
