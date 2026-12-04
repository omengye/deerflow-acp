package deerflow

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/memory"
)

func TestDeleteWaitsForMemoryClaimAfterPreflight(t *testing.T) {
	c, session := stage4QueuedClient(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	claimed := make(chan memory.Job, 1)
	originalRelease := c.service.BeforeResourceRelease
	t.Cleanup(func() { c.service.BeforeResourceRelease = originalRelease })
	c.service.BeforeResourceRelease = func(ctx context.Context, owner, id string) error {
		if originalRelease != nil {
			if err := originalRelease(ctx, owner, id); err != nil {
				return err
			}
		}
		job, err := c.service.Memory.ClaimJob(ctx)
		if err == nil {
			claimed <- job
		}
		return err
	}
	deleted := make(chan error, 1)
	go func() {
		_, err := c.service.DeleteAttachedSession(ctx, c.owner, session.ID)
		deleted <- err
	}()
	var job memory.Job
	select {
	case job = <-claimed:
	case err := <-deleted:
		t.Fatalf("delete returned before the resource release hook: %v", err)
	case <-ctx.Done():
		t.Fatal("delete did not reach resource release")
	}
	select {
	case err := <-deleted:
		t.Fatalf("final purge returned with a live memory lease: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if err := c.service.Memory.AbortJob(ctx, job, context.Canceled); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-deleted:
		if err != nil {
			t.Fatalf("final purge after lease release: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("final purge did not finish")
	}
	if _, err := c.service.Store.Session(ctx, session.ID); !errors.Is(err, harness.ErrNotFound) {
		t.Fatalf("session after final purge: %v", err)
	}
}

// The foreground run completes and the extraction worker records a failed
// request without usage. Both the response and the cleared lease are durable.
func failedMemoryModelForDeletion(t *testing.T) (*Client, memory.Job) {
	t.Helper()
	return savedMemoryResponseForDeletion(t, memory.JobResponse{ErrorCode: "model_request_failed"})
}

func savedMemoryResponseForDeletion(t *testing.T, response memory.JobResponse) (*Client, memory.Job) {
	t.Helper()
	ctx := t.Context()
	c, _, job := stage3Client(t, func(w http.ResponseWriter, _ *http.Request) {
		memoryStage0Completion(t, w, "done", "", nil)
	})
	grant := stage3Grant(t, c, job)
	if first, err := c.service.Memory.DispatchJobCall(ctx, job, grant); err != nil || !first {
		t.Fatalf("memory dispatch: first=%t err=%v", first, err)
	}
	if err := c.service.Memory.SaveJobResponse(ctx, job, response); err != nil {
		t.Fatal(err)
	}
	if err := c.service.Memory.SettleJobResponse(ctx, job); err != nil {
		t.Fatal(err)
	}
	return c, job
}

func TestExplicitDeleteAfterMemoryStreamEndsWithoutUsage(t *testing.T) {
	for _, code := range []string{"usage_missing", "model_stream_failed", "stream_incomplete", "invalid_usage"} {
		t.Run(code, func(t *testing.T) {
			ctx := t.Context()
			c, job := savedMemoryResponseForDeletion(t, memory.JobResponse{Raw: "partial response", ErrorCode: code})
			next, err := c.Run(ctx, job.SessionID, []harness.Content{{Type: "text", Text: "follow-up"}}, nil, nil)
			if err != nil || next.Execution == nil || next.Execution.Status != harness.ExecutionCompleted || next.Execution.RunID == job.RunID {
				t.Fatalf("follow-up after the completed first turn: %+v, %v", next, err)
			}
			if _, err := c.service.DeleteAttachedSession(ctx, c.owner, job.SessionID); err != nil {
				t.Fatal(err)
			}
			var reason, usage string
			err = c.store.DB().QueryRowContext(ctx, "SELECT reason,usage_state FROM memory_job_dispositions WHERE job_id=?", job.ID).Scan(&reason, &usage)
			if err != nil || reason != "session_deleted" || usage != "unknown" {
				t.Fatalf("memory disposition: reason=%q usage=%q err=%v", reason, usage, err)
			}
		})
	}
}

func TestExplicitDeleteFailedMemoryModel(t *testing.T) {
	for _, route := range []string{"attached", "detached", "channel"} {
		t.Run(route, func(t *testing.T) {
			c, job := failedMemoryModelForDeletion(t)
			ctx, db := t.Context(), c.store.DB()
			if route == "attached" {
				_, release, err := c.service.Admit(ctx, c.owner, job.SessionID)
				if err != nil {
					t.Fatal(err)
				}
				_, err = c.service.DeleteAttachedSession(ctx, c.owner, job.SessionID)
				release()
				if !errors.Is(err, harness.ErrBusy) {
					t.Fatalf("live operation should keep session attached: %v", err)
				}
			} else {
				if err := c.CloseSession(ctx, job.SessionID); err != nil {
					t.Fatal(err)
				}
			}
			if route == "channel" {
				if _, err := db.ExecContext(ctx, `INSERT INTO harness_channel_messages
					(instance,account,id,conversation,sender,context,text,status,session_id,client_id,workspace,created_ms)
					VALUES('feishu','bot','inbox','chat','sender','','prompt','sent',?,'sent-key',?,1)`, job.SessionID, job.Workspace); err != nil {
					t.Fatal(err)
				}
				policy := harness.RetentionPolicy{Enabled: true, InactiveDays: 5, ClosedDays: 5, CheckInterval: time.Hour}
				if archived, err := c.service.ArchiveExpiredSession(ctx, job.SessionID, time.Now().AddDate(0, 0, 31), policy); archived || !errors.Is(err, harness.ErrBusy) {
					t.Fatalf("archive of unknown model usage: archived=%t err=%v", archived, err)
				}
			}
			var held int
			if err := db.QueryRow("SELECT held_tokens FROM budget_roots WHERE id=?", job.RootBudgetID).Scan(&held); err != nil || held != 110 {
				t.Fatalf("unknown usage must retain its hold before explicit deletion: %d %v", held, err)
			}
			for attempt := 0; attempt < 2; attempt++ {
				if route == "channel" {
					if released, err := c.service.DeleteChannelSession(ctx, "feishu", "bot", job.SessionID); err != nil || !released {
						t.Fatalf("channel deletion attempt %d: released=%t err=%v", attempt, released, err)
					}
				} else {
					var already bool
					var err error
					if route == "attached" {
						already, err = c.service.DeleteAttachedSession(ctx, c.owner, job.SessionID)
					} else {
						already, err = c.service.DeleteSession(ctx, job.SessionID)
					}
					if err != nil || already != (attempt > 0) {
						t.Fatalf("deletion attempt %d: already=%t err=%v", attempt, already, err)
					}
				}
			}
			var status, reason, usage string
			err := db.QueryRow(`SELECT j.status,d.reason,d.usage_state FROM memory_jobs j
				JOIN memory_job_dispositions d ON d.job_id=j.id WHERE j.id=?`, job.ID).Scan(&status, &reason, &usage)
			if err != nil || status != "discarded" || reason != "session_deleted" || usage != "unknown" {
				t.Fatalf("disposed memory extraction: status=%q reason=%q usage=%q err=%v", status, reason, usage, err)
			}
			var remaining int
			err = db.QueryRow(`SELECT (SELECT count(*) FROM harness_sessions WHERE id=?) +
				(SELECT count(*) FROM budget_roots WHERE id=?)`, job.SessionID, job.RootBudgetID).Scan(&remaining)
			if err != nil || remaining != 0 {
				t.Fatalf("private session and budget remaining: %d err=%v", remaining, err)
			}
			if route == "channel" {
				var receipt string
				var deleted bool
				if err := db.QueryRow(`SELECT status,history_deleted FROM harness_channel_messages WHERE id='inbox'`).Scan(&receipt, &deleted); err != nil || receipt != "sent" || !deleted {
					t.Fatalf("retained delivery receipt: %s deleted=%t err=%v", receipt, deleted, err)
				}
			}
		})
	}
}

func TestExplicitDeleteFailedMemoryModelRequiresEvidence(t *testing.T) {
	for name, change := range map[string]string{
		"extra_root_hold":       "UPDATE budget_roots SET held_tokens=held_tokens+1",
		"invalid_row_estimate":  "UPDATE budget_reservations SET input_tokens=input_tokens+1 WHERE state='unknown'",
		"active_attempt":        "UPDATE budget_attempts SET state='active' WHERE state='unknown'",
		"mismatched_fence":      "UPDATE memory_job_leases SET fence=fence+1",
		"active_lease":          "UPDATE memory_job_leases SET lease_id='worker',lease_ns=123",
		"missing_response":      "UPDATE memory_job_leases SET response_saved=0",
		"missing_usage_record":  "UPDATE memory_job_leases SET settlement=NULL",
		"unconfirmed_error":     "UPDATE memory_job_leases SET error_code=''",
		"unknown_error_code":    "UPDATE memory_job_leases SET error_code='unclassified'",
		"unexpected_error":      "UPDATE memory_job_leases SET error_code='unrecognized'",
		"unmatched_attempt":     "UPDATE memory_job_leases SET worker_attempt_id='other'",
		"unfinished_foreground": "UPDATE harness_executions SET status='running'",
		"shared_root": `INSERT INTO budget_members(id,root_id,session_id,origin_id,parent_id,kind)
			SELECT 'other-job',root_id,'another-session',origin_id,parent_id,kind FROM budget_members WHERE kind='memory_job'`,
	} {
		t.Run(name, func(t *testing.T) {
			c, job := failedMemoryModelForDeletion(t)
			ctx, db := t.Context(), c.store.DB()
			if _, err := db.ExecContext(ctx, change); err != nil {
				t.Fatal(err)
			}
			var before, after int
			row := func() *sql.Row {
				return db.QueryRow("SELECT held_tokens FROM budget_roots WHERE id=?", job.RootBudgetID)
			}
			if err := row().Scan(&before); err != nil {
				t.Fatal(err)
			}
			if _, err := c.service.DeleteAttachedSession(ctx, c.owner, job.SessionID); !errors.Is(err, harness.ErrBusy) {
				t.Fatalf("contradictory memory evidence did not block deletion: %v", err)
			}
			if err := row().Scan(&after); err != nil || before != after || after <= 0 {
				t.Fatalf("deletion refusal altered held tokens: %d -> %d, err=%v", before, after, err)
			}
			var state string
			if err := db.QueryRow("SELECT status FROM memory_jobs WHERE id=?", job.ID).Scan(&state); err != nil || state != "blocked" {
				t.Fatalf("deletion refusal changed memory job: %q err=%v", state, err)
			}
		})
	}
}
