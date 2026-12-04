package runtime

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/memory"
)

// The extractor can still own its job after the foreground reply is visible,
// including between settling model usage and applying the result.
type runningMemoryJob struct{ id string }

func (*runningMemoryJob) Error() string { return "session memory extraction is finishing" }
func (*runningMemoryJob) Unwrap() error { return harness.ErrBusy }

func checkDeletingMemoryJobTx(ctx context.Context, tx *sql.Tx, sessionID string, tables map[string]bool) error {
	if !tables["memory_jobs"] || !tables["memory_job_leases"] {
		return nil
	}
	var job runningMemoryJob
	err := tx.QueryRowContext(ctx, `SELECT j.id FROM harness_runs r
 JOIN memory_jobs j ON j.run_id=r.id AND j.input_id=r.input_id
 JOIN memory_job_leases l ON l.job_id=j.id
 WHERE r.session_id=? AND r.status='completed' AND j.status='running'
 AND l.lease_id<>'' AND l.lease_ns>? LIMIT 1`, sessionID, time.Now().UnixNano()).Scan(&job.id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return &job
}

// The callback releases its SQLite transaction before waiting so the extractor can commit.
// A fresh transaction rechecks every deletion guard, including jobs claimed
// between the attached owner's preflight and the final purge.
func (s *Store) afterMemoryExtraction(ctx context.Context, run func() error) error {
	for {
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		err := run()
		var job *runningMemoryJob
		if !errors.As(err, &job) {
			return err
		}
		if err := s.waitForMemoryJob(ctx, job.id); err != nil {
			if cause := context.Cause(ctx); cause != nil {
				return cause
			}
			return err
		}
	}
}

func (s *Store) waitForMemoryJob(ctx context.Context, id string) error {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			var leased bool
			err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM memory_job_leases
 WHERE job_id=? AND lease_id<>'' AND lease_ns>?)`, id, time.Now().UnixNano()).Scan(&leased)
			if err != nil || !leased {
				return err
			}
		}
	}
}

// A memory extractor can return a failed response without final usage. The
// worker saves that response and releases its lease, but correctly leaves the
// model reservation unknown. Only an explicit purge of the entire private
// budget may discard this history. No usage is settled and no quota is freed
// on a surviving root. An interrupted call without a saved response stays busy.
func failedMemoryCallsForDeletion(tables map[string]bool) string {
	const cte = "WITH failed_memory_calls(operation_id, attempt_id, root_id, held_tokens) AS "
	for _, table := range []string{"memory_jobs", "memory_inputs", "memory_job_leases", "memory_job_dispositions",
		"budget_members", "budget_attempts", "budget_reservations", "budget_roots", "harness_runs", "harness_executions"} {
		if !tables[table] {
			return cte + "(SELECT NULL,NULL,NULL,0 WHERE 0) "
		}
	}
	return cte + `(
 SELECT v.id,a.id,r.id,v.held_tokens
 FROM budget_roots r
 JOIN harness_runs origin ON origin.id=r.root_run_id AND origin.session_id=r.session_id AND origin.status='completed'
 JOIN harness_executions e ON e.run_id=origin.id AND e.session_id=r.session_id
     AND e.input_id=origin.input_id AND e.root_budget_id=r.id AND e.status='completed'
 JOIN memory_jobs j ON j.run_id=origin.id AND j.input_id=origin.input_id
 JOIN memory_inputs i ON i.input_id=j.input_id AND i.run_id=j.run_id AND i.session_id=r.session_id AND i.job_id=j.id
 JOIN memory_job_leases l ON l.job_id=j.id
 JOIN budget_members m ON m.id='memory/'||j.id AND m.kind='memory_job' AND m.root_id=r.id
     AND m.session_id=r.session_id AND m.origin_id=origin.id AND m.parent_id=origin.id
 JOIN budget_attempts a ON a.id=l.worker_attempt_id AND a.fence=l.fence AND a.member_id=m.id
     AND a.root_id=r.id AND a.session_id=r.session_id AND a.state='unknown' AND a.outcome='interrupted'
 JOIN budget_reservations v ON v.id=l.operation_id AND v.attempt_id=a.id AND v.fence=a.fence
     AND v.member_id=m.id AND v.root_id=r.id AND v.session_id=r.session_id
 WHERE r.session_id=?1 AND r.blocked_reason='unknown'
 AND j.status='blocked' AND j.error_code='budget_unknown' AND i.decision='budget_unknown'
 AND l.lease_id='' AND l.lease_ns=0 AND l.response_saved=1 AND l.error_code IN ` + memory.UnknownUsageErrorsSQL + `
 AND CASE WHEN json_valid(CAST(l.settlement AS TEXT)) THEN
     json_type(CAST(l.settlement AS TEXT),'$.Unknown')='true' AND json_type(CAST(l.settlement AS TEXT),'$.Complete')='false' END
 AND v.kind='model' AND v.state='unknown' AND v.settlement_digest='' AND v.usage_json IS NULL
 AND v.input_tokens>=0 AND v.output_cap>=0 AND v.held_tokens=v.input_tokens+v.output_cap
 AND NOT EXISTS(SELECT 1 FROM budget_reservations other WHERE other.attempt_id=a.id AND other.id<>v.id)
 AND NOT EXISTS(SELECT 1 FROM budget_members other WHERE other.root_id=r.id AND other.session_id<>r.session_id)
) `
}
