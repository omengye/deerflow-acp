package runtime

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/learning"
	"github.com/omengye/deerflow-acp/go-harness/internal/memory"
)

// purgeSession removes a detached foreground session and its private durable
// state in one transaction. The caller must hold a coordinator deletion fence.
// Terminal background task graphs are removed with their parent and children.
func (s *Store) purgeSession(ctx context.Context, id string, automatic bool) (bool, []string, error) {
	return s.purgeSessionWithHistory(ctx, id, automatic, nil, nil)
}

func (s *Store) checkSessionDeletion(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	tables, err := sessionTables(ctx, tx)
	if err != nil {
		return err
	}
	_, _, err = sessionDeletionTargetsTx(ctx, tx, id, tables, false)
	return err
}

func sessionDeletionTargetsTx(ctx context.Context, tx *sql.Tx, id string, tables map[string]bool, automatic bool) ([]string, []string, error) {
	children, tasks, err := prepareBackgroundGraphTx(ctx, tx, id, tables, automatic)
	if err != nil {
		return nil, nil, err
	}
	var unresolved bool
	if err = tx.QueryRowContext(ctx, sessionCleanupReceiptBlockerSQL, id).Scan(&unresolved); err != nil {
		return nil, nil, err
	}
	if unresolved {
		return nil, nil, harness.ErrReceiptConflict
	}
	targets := append(children, id)
	for _, target := range targets {
		if automatic {
			err = checkArchiveExecutionTx(ctx, tx, target, tables)
		} else {
			if err = checkDeletingMemoryJobTx(ctx, tx, target, tables); err != nil {
				return nil, nil, err
			}
			err = checkDeleteExecutionTx(ctx, tx, target, tables)
		}
		if err != nil {
			return nil, nil, err
		}
	}
	return targets, tasks, nil
}

func (s *Store) purgeSessionWithHistory(ctx context.Context, id string, automatic bool, history *channelSessionHistory, topicRevision *int64) (bool, []string, error) {
	if id == "" {
		return false, nil, harness.ErrInvalidInput
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, nil, err
	}
	defer tx.Rollback()
	if history != nil {
		if err = history.remove(ctx, tx, id); err != nil {
			return false, nil, err
		}
		if !history.releaseLocal {
			return false, nil, tx.Commit()
		}
	}
	if topicRevision != nil {
		if _, err = tx.ExecContext(ctx, "UPDATE harness_node_meta SET value=value WHERE key=?", personalHomeKey); err != nil {
			return false, nil, err
		}
		if err = requirePastTopic(ctx, tx, id, *topicRevision); err != nil {
			return false, nil, err
		}
		var pending bool
		if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM harness_approvals WHERE session_id=? AND decision='pending')", id).Scan(&pending); err != nil {
			return false, nil, err
		}
		if pending {
			return false, nil, harness.ErrBusy
		}
	}
	var exists bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM harness_sessions WHERE id=?)`, id).Scan(&exists); err != nil {
		return false, nil, err
	}
	if !exists {
		return true, nil, tx.Commit()
	}
	// Acquire SQLite's writer slot before checking task state. A concurrent
	// native transition must finish first or make this transaction fail.
	if _, err = tx.ExecContext(ctx, `UPDATE harness_sessions SET updated_at=updated_at WHERE id=?`, id); err != nil {
		return false, nil, err
	}
	tables, err := sessionTables(ctx, tx)
	if err != nil {
		return false, nil, err
	}
	targets, tasks, err := sessionDeletionTargetsTx(ctx, tx, id, tables, automatic)
	if err != nil {
		return false, nil, err
	}
	var paths []string
	for _, target := range targets {
		if err = deleteNativeSessionsTx(ctx, tx, target); err != nil {
			return false, nil, err
		}
		if err = learning.ForgetSessionTx(ctx, tx, target); err != nil {
			return false, nil, err
		}
		if err = memory.DiscardSessionJobsTx(ctx, tx, target); err != nil {
			return false, nil, err
		}
		if !tables["harness_assets"] {
			continue
		}
		rows, e := tx.QueryContext(ctx, `SELECT path FROM harness_assets WHERE session_id=?`, target)
		if e != nil {
			return false, nil, e
		}
		for rows.Next() {
			var path string
			if e = rows.Scan(&path); e != nil {
				break
			}
			paths = append(paths, path)
		}
		if e == nil {
			e = rows.Err()
		}
		rows.Close()
		if e != nil {
			return false, nil, e
		}
	}
	if err = purgeBackgroundGraphTx(ctx, tx, tasks, tables); err != nil {
		return false, nil, err
	}
	// Delete leaf rows before their parents. Optional subsystems create tables
	// only when configured; every query here has a fixed, audited table name.
	steps := []struct{ table, query string }{
		{"harness_session_budget_changes", `DELETE FROM harness_session_budget_changes WHERE session_id=?`},
		{"harness_steering", `DELETE FROM harness_steering WHERE session_id=?`},
		{"harness_goals", `DELETE FROM harness_goals WHERE session_id=?`},
		{"harness_goal_runs", `DELETE FROM harness_goal_runs WHERE session_id=?`},
		{"harness_wechat_threads", `DELETE FROM harness_wechat_threads WHERE session_id=?`},
		{"harness_channel_threads", `DELETE FROM harness_channel_threads WHERE session_id=?`},
		{"harness_channel_messages", `UPDATE harness_channel_messages SET status='ignored' WHERE session_id=? AND status='waiting_task'`},
		{"harness_channel_runs", `DELETE FROM harness_channel_runs WHERE session_id=?`},
		{"harness_task_notes", `DELETE FROM harness_task_notes WHERE session_id=?`},
		{"memory_facts_fts", `DELETE FROM memory_facts_fts WHERE scope_key IN (SELECT key FROM memory_scopes WHERE kind='session' AND subject=?)`},
		{"memory_fts_state", `DELETE FROM memory_fts_state WHERE scope_key IN (SELECT key FROM memory_scopes WHERE kind='session' AND subject=?)`},
		{"memory_fact_revisions", `DELETE FROM memory_fact_revisions WHERE fact_id IN (SELECT f.id FROM memory_facts f JOIN memory_scopes sc ON sc.key=f.scope_key WHERE sc.kind='session' AND sc.subject=?)`},
		{"memory_facts", `DELETE FROM memory_facts WHERE scope_key IN (SELECT key FROM memory_scopes WHERE kind='session' AND subject=?)`},
		{"memory_staged_facts", `DELETE FROM memory_staged_facts WHERE run_id IN (SELECT id FROM harness_runs WHERE session_id=?)`},
		{"memory_extraction_audit", `DELETE FROM memory_extraction_audit WHERE run_id IN (SELECT id FROM harness_runs WHERE session_id=?)`},
		{"memory_scopes", `DELETE FROM memory_scopes WHERE kind='session' AND subject=?`},
		{"df_skill_collection_jobs", `DELETE FROM df_skill_collection_jobs WHERE session_id=?`},
		{"df_skill_signals", `DELETE FROM df_skill_signals WHERE session_id=?`},
		{"harness_skill_reads", `DELETE FROM harness_skill_reads WHERE session_id=?`},
		{"harness_skill_outcomes", `DELETE FROM harness_skill_outcomes WHERE session_id=?`},
		{"harness_artifact_owners", `DELETE FROM harness_artifact_owners WHERE session_id=?`},
		{"harness_artifacts", `DELETE FROM harness_artifacts WHERE session_id=?`},
		{"harness_input_assets", `DELETE FROM harness_input_assets WHERE input_id IN (SELECT i.id FROM harness_inputs i JOIN harness_runs r ON r.id=i.run_id WHERE r.session_id=?)`},
		{"harness_assets", `DELETE FROM harness_assets WHERE session_id=?`},
		{"harness_agent_attempts", `DELETE FROM harness_agent_attempts WHERE invocation_id IN (SELECT i.id FROM harness_agent_invocations i JOIN budget_roots r ON r.id=i.root_id WHERE r.session_id=?)`},
		{"harness_task_tree_stops", `DELETE FROM harness_task_tree_stops WHERE root_id IN (SELECT id FROM budget_roots WHERE session_id=?)`},
		{"harness_role_context_stages", `DELETE FROM harness_role_context_stages WHERE run_id IN (SELECT id FROM harness_runs WHERE session_id=?)`},
		{"harness_role_contexts", `DELETE FROM harness_role_contexts WHERE session_id=?`},
		{"harness_agent_invocations", `DELETE FROM harness_agent_invocations WHERE root_id IN (SELECT id FROM budget_roots WHERE session_id=?)`},
		{"harness_agent_roots", `DELETE FROM harness_agent_roots WHERE root_id IN (SELECT id FROM budget_roots WHERE session_id=?)`},
		{"budget_tool_continuations", `DELETE FROM budget_tool_continuations WHERE parent_id IN (SELECT v.id FROM budget_reservations v JOIN budget_roots r ON r.id=v.root_id WHERE r.session_id=?) OR child_id IN (SELECT v.id FROM budget_reservations v JOIN budget_roots r ON r.id=v.root_id WHERE r.session_id=?)`},
		{"budget_reservations", `DELETE FROM budget_reservations WHERE root_id IN (SELECT id FROM budget_roots WHERE session_id=?)`},
		{"budget_attempts", `DELETE FROM budget_attempts WHERE root_id IN (SELECT id FROM budget_roots WHERE session_id=?)`},
		{"budget_members", `DELETE FROM budget_members WHERE root_id IN (SELECT id FROM budget_roots WHERE session_id=?)`},
		{"budget_roots", `DELETE FROM budget_roots WHERE session_id=?`},
		{"harness_execution_grants", `DELETE FROM harness_execution_grants WHERE run_id IN (SELECT id FROM harness_runs WHERE session_id=?)`},
		{"harness_execution_wakeups", `DELETE FROM harness_execution_wakeups WHERE run_id IN (SELECT id FROM harness_runs WHERE session_id=?)`},
		{"harness_automatic_continuations", `DELETE FROM harness_automatic_continuations WHERE session_id=?`},
		{"harness_task_deliveries", `DELETE FROM harness_task_deliveries WHERE session_id=?`},
		{"harness_notification_work", `DELETE FROM harness_notification_work WHERE session_id=?`},
		{"harness_automatic_stops", `DELETE FROM harness_automatic_stops WHERE session_id=?`},
		{"harness_execution_audits", `DELETE FROM harness_execution_audits WHERE run_id IN (SELECT id FROM harness_runs WHERE session_id=?)`},
		{"harness_execution_intents", `DELETE FROM harness_execution_intents WHERE run_id IN (SELECT id FROM harness_runs WHERE session_id=?)`},
		{"harness_execution_attempts", `DELETE FROM harness_execution_attempts WHERE run_id IN (SELECT id FROM harness_runs WHERE session_id=?)`},
		{"harness_continuation_sources", `DELETE FROM harness_continuation_sources WHERE parent_session_id=?`},
		{"harness_role_results", `DELETE FROM harness_role_results WHERE session_id=?`},
		{"harness_executions", `DELETE FROM harness_executions WHERE session_id=?`},
		{"harness_tool_reconciliations", `DELETE FROM harness_tool_reconciliations WHERE run_id IN (SELECT id FROM harness_runs WHERE session_id=?)`},
		{"harness_tool_receipts", `DELETE FROM harness_tool_receipts WHERE session_id=?`},
		{"harness_approvals", `DELETE FROM harness_approvals WHERE session_id=?`},
		{"eino_checkpoints", `DELETE FROM eino_checkpoints WHERE id IN (SELECT 'harness/turn/v1/'||id FROM harness_runs WHERE session_id=?)`},
		{"eino_session_events", `DELETE FROM eino_session_events WHERE session_id=?`},
		{"harness_events", `DELETE FROM harness_events WHERE session_id=?`},
		{"harness_inputs", `DELETE FROM harness_inputs WHERE run_id IN (SELECT id FROM harness_runs WHERE session_id=?)`},
		{"harness_prompt_submissions", `DELETE FROM harness_prompt_submissions WHERE session_id=?`},
		{"harness_runs", `DELETE FROM harness_runs WHERE session_id=?`},
		{"harness_session_configs", `DELETE FROM harness_session_configs WHERE session_id=?`},
		{"harness_sessions", `DELETE FROM harness_sessions WHERE id=?`},
	}
	for _, target := range targets {
		for _, step := range steps {
			if !tables[step.table] {
				continue
			}
			// Only the budget continuation statement has two placeholders.
			if step.table == "budget_tool_continuations" {
				_, err = tx.ExecContext(ctx, step.query, target, target)
			} else {
				_, err = tx.ExecContext(ctx, step.query, target)
			}
			if err != nil {
				return false, nil, err
			}
		}
	}
	// Delete only the reference. A malformed optional preference must not
	// block normal session deletion.
	if tables["harness_node_meta"] {
		home, err := readHomeTx(ctx, tx)
		if err != nil {
			return false, nil, err
		}
		before := len(home.PastSessions)
		home.PastSessions = slices.DeleteFunc(home.PastSessions, func(ref PastSession) bool {
			return slices.Contains(targets, ref.SessionID)
		})
		if cleared := slices.Contains(targets, home.MainSessionID); cleared || len(home.PastSessions) != before {
			if cleared {
				home.MainSessionID, home.MainOrigin = "", ""
			}
			if err = writeHomeTx(ctx, tx, &home); err != nil {
				return false, nil, err
			}
		}
	}
	if err = tx.Commit(); err != nil {
		return false, nil, err
	}
	return false, paths, nil
}

func sessionTables(ctx context.Context, tx *sql.Tx) (map[string]bool, error) {
	// Match SQLite's ASCII case-insensitive identifier lookup even when
	// an older database preserved a different spelling in sqlite_master.
	rows, err := tx.QueryContext(ctx, `SELECT lower(name) FROM sqlite_master WHERE type='table'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	tables := make(map[string]bool)
	for rows.Next() {
		var name string
		if err = rows.Scan(&name); err != nil {
			return nil, err
		}
		tables[name] = true
	}
	return tables, rows.Err()
}

func (s *Service) DeleteSession(ctx context.Context, id string) (bool, error) {
	return s.deleteDetachedSession(ctx, id, nil, nil)
}

func (s *Service) DeletePersonalTopic(ctx context.Context, id string, expected int64) (bool, error) {
	return s.deleteDetachedSession(ctx, id, nil, &expected)
}

func (s *Service) deleteDetachedSession(ctx context.Context, id string, history *channelSessionHistory, topicRevision *int64) (bool, error) {
	release, err := s.Coordinator.ReserveCleanup(id)
	if err != nil {
		return false, err
	}
	defer release()
	alreadyDeleted, paths, err := s.Store.purgeSessionWithHistory(ctx, id, false, history, topicRevision)
	if err != nil {
		return false, err
	}
	if history != nil && !history.releaseLocal {
		return false, nil
	}
	if s.Assets != nil {
		if alreadyDeleted {
			err = s.Assets.CleanupOrphans(ctx)
		} else {
			err = s.Assets.RemoveOrphans(ctx, paths)
		}
		if err != nil {
			return alreadyDeleted, postDeletionError(err)
		}
	}
	if s.SessionCleanup != nil {
		err = errors.Join(err, s.SessionCleanup(id))
	}
	return alreadyDeleted, postDeletionError(err)
}

// Cleanup follows the durable purge. Do not unwrap a cleanup error into a
// pre-delete busy/permission/receipt refusal: callers must retain their delete
// intent and retry, since the business rows have already gone.
func postDeletionError(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("session deletion committed; resource cleanup incomplete: %v", err)
}

// DeleteExpiredSession is retained for source compatibility. Automatic expiry
// now archives and releases regenerable caches; it never purges user history.
// Deprecated: use ArchiveExpiredSession.
func (s *Service) DeleteExpiredSession(ctx context.Context, id string, now time.Time, policy harness.RetentionPolicy) (bool, error) {
	return s.ArchiveExpiredSession(ctx, id, now, policy)
}

// DeleteAttachedSession handles ACP deletion of an idle session owned by the
// calling connection. A detached session follows the management path. Once
// admitted, resource release and purge finish under a bounded cleanup context
// even if the client disconnects while waiting for its response.
func (s *Service) DeleteAttachedSession(ctx context.Context, owner, id string) (bool, error) {
	return s.deleteAttachedSession(ctx, owner, id, false)
}

// DiscardUnusedTeamSession is only for an authenticated binding failure.
// Never follow a detached session or remove evidence of an admitted prompt.
func (s *Service) DiscardUnusedTeamSession(ctx context.Context, owner, id string) error {
	_, err := s.deleteAttachedSession(ctx, owner, id, true)
	return err
}

func (s *Service) deleteAttachedSession(ctx context.Context, owner, id string, unusedTeamOnly bool) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	// A post-turn model request has a 60s deadline and a final settlement.
	memoryDeadline := time.Now().Add(70 * time.Second)
	const cleanupTimeout = 30 * time.Second
	finish, err := s.Coordinator.ReserveOwnerCleanup(ctx, id, owner, func(check context.Context, id string) error {
		check, cancel := context.WithDeadlineCause(check, memoryDeadline, harness.ErrBusy)
		defer cancel()
		return s.Store.afterMemoryExtraction(check, func() error {
			if unusedTeamOnly {
				// ReserveOwnerCleanup fences prompt admission through the purge.
				x, err := s.Store.Session(check, id)
				if err != nil || x.Team == nil {
					return harness.ErrPermissionDenied
				}
				var started bool
				if err := s.Store.db.QueryRowContext(check, "SELECT EXISTS(SELECT 1 FROM harness_runs WHERE session_id=?)", id).Scan(&started); err != nil {
					return err
				}
				if started {
					return harness.ErrPermissionDenied
				}
			}
			return s.Store.checkSessionDeletion(check, id)
		})
	})
	if !unusedTeamOnly && errors.Is(err, harness.ErrNotAttached) {
		return s.DeleteSession(ctx, id)
	}
	if err != nil {
		return false, err
	}
	restore := true
	defer func() { finish(restore) }()
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	if err = joinSessionUpdates(cleanup, s.stopSessionUpdates(owner, id)); err != nil {
		return false, err
	}
	if s.Resources != nil {
		if s.BeforeResourceRelease != nil {
			if err = s.BeforeResourceRelease(cleanup, owner, id); err != nil {
				return false, err
			}
		}
		if err = s.Resources.Release(cleanup, owner, id); err != nil {
			return false, err
		}
	}
	// Resource release may have retired the MCP generation. If SQL later fails,
	// leave the durable session detached so a fresh load must rebind resources.
	restore = false
	s.clearDecisions(owner, id)
	// The worker may have claimed a queued job after preflight. Recheck under
	// the writer transaction, still fenced against another foreground owner.
	purge, stop := context.WithDeadlineCause(context.WithoutCancel(ctx), memoryDeadline.Add(cleanupTimeout), harness.ErrBusy)
	defer stop()
	var alreadyDeleted bool
	var paths []string
	err = s.Store.afterMemoryExtraction(purge, func() (err error) {
		alreadyDeleted, paths, err = s.Store.purgeSession(purge, id, false)
		return err
	})
	if err != nil {
		return false, err
	}
	if s.Assets != nil {
		if alreadyDeleted {
			err = s.Assets.CleanupOrphans(purge)
		} else {
			err = s.Assets.RemoveOrphans(purge, paths)
		}
		if err != nil {
			return alreadyDeleted, postDeletionError(err)
		}
	}
	if s.SessionCleanup != nil {
		err = errors.Join(err, s.SessionCleanup(id))
	}
	return alreadyDeleted, postDeletionError(err)
}
