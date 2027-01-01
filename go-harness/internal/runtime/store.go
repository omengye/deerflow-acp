package runtime

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/assets"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
	"github.com/omengye/deerflow-acp/go-harness/internal/learning"
)

type Store struct {
	nodeID       string
	db           *sql.DB
	adkDefault   atomic.Bool
	taskCommands sync.Map // task/attempt -> *liveTaskCommands
	// Set during host construction before accepting work. Lifecycle writes use
	// the same transaction as accepted input and terminal run state.
	// CheckAutomationTx must use the supplied transaction and never acquire manager locks.
	CheckAutomationTx  func(context.Context, *sql.Tx, harness.Session) error
	BudgetLedger       *budget.Ledger
	BudgetLimits       harness.BudgetLimits
	Learning           *learning.Store
	CaptureSkillOracle func(context.Context, *sql.Tx, string) error
	CaptureMemoryInput func(context.Context, *sql.Tx, harness.RunRequest, int64, []byte) error
}

func NewStore(ctx context.Context, db *sql.DB) (*Store, error) {
	_, err := db.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS harness_sessions (id TEXT PRIMARY KEY, cwd TEXT NOT NULL, title TEXT NOT NULL, mode TEXT NOT NULL, model TEXT NOT NULL, created_at TEXT NOT NULL, updated_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS harness_session_configs (session_id TEXT PRIMARY KEY REFERENCES harness_sessions(id),approval_mode TEXT NOT NULL DEFAULT 'auto',subagents INTEGER NOT NULL DEFAULT 1,version INTEGER NOT NULL DEFAULT 1,role_config TEXT NOT NULL DEFAULT '{}');
CREATE TABLE IF NOT EXISTS harness_node_meta (key TEXT PRIMARY KEY,value TEXT NOT NULL);
CREATE UNIQUE INDEX IF NOT EXISTS managed_scope ON harness_session_configs(json_extract(role_config,'$.team.scopeId')) WHERE json_extract(role_config,'$.team.scopeId') IS NOT NULL;
CREATE TABLE IF NOT EXISTS harness_runs (id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES harness_sessions(id), input_id TEXT UNIQUE NOT NULL, status TEXT NOT NULL, stop_reason TEXT NOT NULL DEFAULT '', error TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, updated_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS harness_inputs (id TEXT PRIMARY KEY, run_id TEXT UNIQUE NOT NULL REFERENCES harness_runs(id), content BLOB NOT NULL);
CREATE TABLE IF NOT EXISTS harness_permission_reviews (
 id TEXT PRIMARY KEY,run_id TEXT NOT NULL REFERENCES harness_runs(id) ON DELETE CASCADE,
 intent_id TEXT NOT NULL,call_id TEXT NOT NULL,binding TEXT NOT NULL,operation TEXT NOT NULL,
 decision TEXT NOT NULL,reason TEXT NOT NULL,scripts TEXT NOT NULL,summary BLOB NOT NULL,
 UNIQUE(run_id,intent_id));
CREATE INDEX IF NOT EXISTS permission_review_rejections ON harness_permission_reviews(run_id,operation,decision);
CREATE TABLE IF NOT EXISTS harness_prompt_submissions (session_id TEXT NOT NULL REFERENCES harness_sessions(id) ON DELETE CASCADE, submission_key TEXT NOT NULL, run_id TEXT NOT NULL, PRIMARY KEY(session_id,submission_key));
CREATE TABLE IF NOT EXISTS harness_events (sequence INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT NOT NULL REFERENCES harness_sessions(id), run_id TEXT NOT NULL, event BLOB NOT NULL);
CREATE INDEX IF NOT EXISTS harness_events_session ON harness_events(session_id,sequence);
CREATE INDEX IF NOT EXISTS harness_events_run ON harness_events(run_id,sequence);
CREATE INDEX IF NOT EXISTS harness_runs_session ON harness_runs(session_id,created_at,id);
CREATE TABLE IF NOT EXISTS harness_approvals (id TEXT PRIMARY KEY, session_id TEXT NOT NULL, run_id TEXT NOT NULL, intent BLOB NOT NULL, decision TEXT NOT NULL, updated_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS harness_workspace_approvals (
  id TEXT PRIMARY KEY, workspace TEXT NOT NULL, tool TEXT NOT NULL, scope TEXT NOT NULL,
  digest BLOB NOT NULL UNIQUE, created_at TEXT NOT NULL, operation_kind TEXT NOT NULL DEFAULT '', command_info TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS harness_tool_receipts (run_id TEXT NOT NULL REFERENCES harness_runs(id), tool_call_id TEXT NOT NULL, session_id TEXT NOT NULL REFERENCES harness_sessions(id), state TEXT NOT NULL, version INTEGER NOT NULL, receipt BLOB NOT NULL, PRIMARY KEY(run_id,tool_call_id));
CREATE INDEX IF NOT EXISTS harness_tool_receipts_session ON harness_tool_receipts(session_id,state);
CREATE TABLE IF NOT EXISTS harness_tool_reconciliations (run_id TEXT NOT NULL, tool_call_id TEXT NOT NULL, version INTEGER NOT NULL, review BLOB NOT NULL, PRIMARY KEY(run_id,tool_call_id,version), FOREIGN KEY(run_id,tool_call_id) REFERENCES harness_tool_receipts(run_id,tool_call_id));
`)
	if err != nil {
		return nil, err
	}
	if err = migrateWorkspaceApprovals(ctx, db); err != nil {
		return nil, err
	}
	if err = migrateWindowBounds(ctx, db); err != nil {
		return nil, err
	}
	if err = migrateGoals(ctx, db); err != nil {
		return nil, err
	}
	if err = migrateSessionRetention(ctx, db); err != nil {
		return nil, err
	}
	if err = migrateConversation(ctx, db); err != nil {
		return nil, err
	}
	if err = migrateSessionThinking(ctx, db); err != nil {
		return nil, err
	}
	if err = migrateSessionBudget(ctx, db); err != nil {
		return nil, err
	}
	if err = migrateSessionReasoning(ctx, db); err != nil {
		return nil, err
	}
	if err = migrateExecutions(ctx, db); err != nil {
		return nil, err
	}
	if err = migrateSteering(ctx, db); err != nil {
		return nil, err
	}
	if err = migrateBackgroundSteering(ctx, db); err != nil {
		return nil, err
	}
	if err = migrateContinuations(ctx, db); err != nil {
		return nil, err
	}
	if err = migrateAutomaticContinuations(ctx, db); err != nil {
		return nil, err
	}
	if err = migrateRoleContexts(ctx, db); err != nil {
		return nil, err
	}
	if err = migrateRoleResults(ctx, db); err != nil {
		return nil, err
	}
	if err = migrateSkillEvidence(ctx, db); err != nil {
		return nil, err
	}
	if err = migrateTaskContext(ctx, db); err != nil {
		return nil, err
	}
	if err = migratePersonalChannels(ctx, db); err != nil {
		return nil, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	if err = migratePersonalHome(ctx, tx); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	if err = learning.Migrate(ctx, tx); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	if err = migrateSessionEngines(ctx, tx); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	if _, err = db.ExecContext(ctx, "INSERT OR IGNORE INTO harness_node_meta(key,value) VALUES('node_id',?)", NewID()); err != nil {
		return nil, err
	}
	if err = migratePermissionAudit(ctx, db); err != nil {
		return nil, err
	}
	store := &Store{db: db}
	if err = db.QueryRowContext(ctx, "SELECT value FROM harness_node_meta WHERE key='node_id'").Scan(&store.nodeID); err != nil {
		return nil, err
	}
	return store, nil
}

func NewID() string     { return rand.Text() }
func timestamp() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func (s *Store) CreateSession(ctx context.Context, cwd, model string) (harness.Session, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return harness.Session{}, err
	}
	defer tx.Rollback()
	x, err := s.createSessionTx(ctx, tx, cwd, model)
	if err != nil {
		return harness.Session{}, err
	}
	return x, tx.Commit()
}

func (s *Store) createSessionTx(ctx context.Context, tx *sql.Tx, cwd, model string) (harness.Session, error) {
	x := harness.Session{ID: NewID(), CWD: cwd, Mode: "default", Model: model, CreatedAt: time.Now().UTC()}
	x.UpdatedAt = x.CreatedAt
	_, err := tx.ExecContext(ctx, `INSERT INTO harness_sessions(id,cwd,title,mode,model,created_at,updated_at) VALUES(?,?,?,?,?,?,?)`, x.ID, x.CWD, x.Title, x.Mode, x.Model, x.CreatedAt.Format(time.RFC3339Nano), x.UpdatedAt.Format(time.RFC3339Nano))
	if err != nil {
		return x, err
	}
	engine := EngineEino
	if s.adkDefault.Load() {
		engine = EngineADK
	}
	_, err = s.createEngineTx(ctx, tx, x.ID, engine, 0)
	return x, err
}

type scanner interface{ Scan(...any) error }

const sessionColumns = `s.id,s.cwd,s.title,s.mode,s.model,s.created_at,s.updated_at,COALESCE(c.approval_mode,'auto'),COALESCE(c.subagents,1),COALESCE(c.version,1),COALESCE(c.reasoning_effort,''),COALESCE(c.thinking_mode,''),COALESCE(c.max_run_tokens,0),COALESCE(c.max_run_model_calls,0),COALESCE(c.max_run_tool_calls,0),COALESCE(c.budget_version,0),COALESCE(c.role_config,'{}')`

func (s *Store) capturePersonalOracle(ctx context.Context, tx *sql.Tx, id string) error {
	var managed bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM harness_runs r JOIN harness_session_configs c ON r.session_id=c.session_id WHERE r.id=? AND (c.approval_mode IN ('team_controlled','team_tools') OR json_extract(c.role_config,'$.team') IS NOT NULL))`, id).Scan(&managed)
	if err != nil || managed {
		return err
	}
	return s.CaptureSkillOracle(ctx, tx, id)
}

func scanSession(row scanner) (harness.Session, error) {
	var x harness.Session
	var created, updated, selection string
	err := row.Scan(&x.ID, &x.CWD, &x.Title, &x.Mode, &x.Model, &created, &updated, &x.ApprovalMode, &x.Subagents, &x.ConfigVersion, &x.ReasoningEffort, &x.ThinkingMode, &x.MaxRunTokens, &x.MaxRunModelCalls, &x.MaxRunToolCalls, &x.BudgetVersion, &selection)
	if errors.Is(err, sql.ErrNoRows) {
		return x, harness.ErrNotFound
	}
	if err != nil {
		return x, err
	}
	if err = json.Unmarshal([]byte(selection), &x.SessionSelection); err != nil {
		return x, err
	}
	x.CreatedAt, err = time.Parse(time.RFC3339Nano, created)
	if err != nil {
		return x, err
	}
	x.UpdatedAt, err = time.Parse(time.RFC3339Nano, updated)
	return x, err
}
func (s *Store) Session(ctx context.Context, id string) (harness.Session, error) {
	return scanSession(s.db.QueryRowContext(ctx, `SELECT `+sessionColumns+` FROM harness_sessions s LEFT JOIN harness_session_configs c ON c.session_id=s.id WHERE s.id=?`, id))
}

// ManagementSession resolves an existing foreground session without requiring
// a live ACP attachment. The local management token is the authority boundary.
func (s *Store) ManagementSession(ctx context.Context, id string) (harness.Session, error) {
	if err := s.requireForegroundSession(ctx, id); err != nil {
		return harness.Session{}, err
	}
	return s.Session(ctx, id)
}
func (s *Store) List(ctx context.Context, cwd, cursor string, limit int) ([]harness.Session, error) {
	children, err := s.hasBackgroundSessions(ctx)
	if err != nil {
		return nil, err
	}
	query := `SELECT ` + sessionColumns + ` FROM harness_sessions s LEFT JOIN harness_session_configs c ON c.session_id=s.id WHERE (?='' OR s.cwd=?) AND s.id>?`
	if children {
		query += ` AND NOT EXISTS(SELECT 1 FROM harness_background_specs b WHERE b.child_session_id=s.id)`
	}
	query += ` ORDER BY s.id LIMIT ?`
	rows, err := s.db.QueryContext(ctx, query, cwd, cwd, cursor, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]harness.Session, 0)
	for rows.Next() {
		x, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, x)
	}
	return result, rows.Err()
}

// ListForManagement is a bounded host-only inventory. Background child
// sessions remain internal even on the authenticated local control channel.
func (s *Store) ListForManagement(ctx context.Context, limit int) ([]harness.Session, error) {
	if limit < 1 || limit > 1001 {
		return nil, harness.ErrInvalidInput
	}
	children, err := s.hasBackgroundSessions(ctx)
	if err != nil {
		return nil, err
	}
	query := `SELECT ` + sessionColumns + ` FROM harness_sessions s LEFT JOIN harness_session_configs c ON c.session_id=s.id`
	if children {
		query += ` WHERE NOT EXISTS(SELECT 1 FROM harness_background_specs b WHERE b.child_session_id=s.id)`
	}
	query += ` ORDER BY s.updated_at DESC,s.id DESC LIMIT ?`
	rows, err := s.db.QueryContext(ctx, query, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]harness.Session, 0, min(limit, 1000))
	for rows.Next() {
		x, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, x)
	}
	return result, rows.Err()
}
func (s *Store) SetMode(ctx context.Context, id, mode string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE harness_sessions SET mode=?,updated_at=? WHERE id=?`, mode, timestamp(), id)
	return err
}

type runAdmissionKey struct{}

// WithRunAdmission records the host-owned source of an accepted run or resume
// in the same transaction that admits the attempt.
func WithRunAdmission(ctx context.Context, record func(context.Context, *sql.Tx, string, string) error) context.Context {
	return context.WithValue(ctx, runAdmissionKey{}, record)
}

func recordRunAdmission(ctx context.Context, tx *sql.Tx, sessionID, runID string) error {
	if record, ok := ctx.Value(runAdmissionKey{}).(func(context.Context, *sql.Tx, string, string) error); ok {
		return record(ctx, tx, sessionID, runID)
	}
	return nil
}

// BeginRun atomically records accepted input and its replay event before the
// model sees it. Recovery can distinguish accepted input from a finished turn.
func (s *Store) BeginRun(ctx context.Context, req harness.RunRequest, prepared ...*assets.Prepared) error {
	return s.beginRun(ctx, req, nil, prepared...)
}

func (s *Store) beginRun(ctx context.Context, req harness.RunRequest, submission *PromptSubmission, prepared ...*assets.Prepared) error {
	input, err := json.Marshal(req.Input)
	if err != nil {
		return err
	}
	user, err := json.Marshal(submission.userEvent(req.Session.ID, req.RunID, req.Input))
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if s.BudgetLedger != nil {
		if req.RootBudgetID == "" || req.RootBudgetID != req.RunID {
			return fmt.Errorf("%w: new run requires its own root budget", harness.ErrInvalidInput)
		}
		if err = s.BudgetLedger.CreateRootTx(ctx, tx, budget.RootSpec{RootBudgetID: req.RootBudgetID, SessionID: req.Session.ID, RootRunID: req.RunID, Limits: req.Session.EffectiveBudget(s.BudgetLimits)}); err != nil {
			return err
		}
		if err = s.BudgetLedger.BeginAttemptTx(ctx, tx, foregroundBudgetScope(req)); err != nil {
			return err
		}
	}
	now := timestamp()
	if _, err = tx.ExecContext(ctx, `INSERT INTO harness_runs(id,session_id,input_id,status,created_at,updated_at) VALUES(?,?,?,'running',?,?)`, req.RunID, req.Session.ID, req.InputID, now, now); err != nil {
		return err
	}
	if err = validateRunAdmissionTx(ctx, tx, req.Session.ID, req.RunID); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO harness_inputs VALUES(?,?,?)`, req.InputID, req.RunID, input); err != nil {
		return err
	}
	if err = submission.record(ctx, tx, req.Session.ID, req.RunID); err != nil {
		return err
	}
	if lease, ok := ctx.Value(executionLeaseKey{}).(ExecutionLease); ok {
		if s.BudgetLedger == nil {
			return executionInvalid("durable execution requires budget ledger")
		}
		if _, err = s.BeginExecutionTx(ctx, tx, req, lease.OwnerID, lease.Scope); err != nil {
			return err
		}
	}
	// A scheduled run owns its event stream even on an engine without
	// durable checkpoints. Bind it before the input and run become visible.
	if err = recordRunAdmission(ctx, tx, req.Session.ID, req.RunID); err != nil {
		return err
	}
	for _, p := range prepared {
		if p != nil {
			if err = p.Attach(ctx, tx, req.InputID); err != nil {
				return err
			}
		}
	}
	event, err := tx.ExecContext(ctx, `INSERT INTO harness_events(session_id,run_id,event) VALUES(?,?,?)`, req.Session.ID, req.RunID, user)
	if err != nil {
		return err
	}
	if submission != nil {
		submission.sequence, err = event.LastInsertId()
		if err != nil {
			return err
		}
	}
	if s.CaptureMemoryInput != nil && !req.Session.TeamControlled() {
		sequence, err := event.LastInsertId()
		if err != nil {
			return err
		}
		if err = s.CaptureMemoryInput(ctx, tx, req, sequence, input); err != nil {
			return err
		}
	}
	if s.Learning != nil && !req.Session.TeamControlled() {
		sequence, err := event.LastInsertId()
		if err != nil {
			return err
		}
		if err = s.Learning.CaptureInputTx(ctx, tx, req, sequence, input); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE harness_sessions SET updated_at=? WHERE id=?`, now, req.Session.ID); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *Store) Append(ctx context.Context, e harness.RunEvent, stores ...*assets.Store) (harness.RunEvent, error) {
	if e.Kind == "image_delta" {
		if len(stores) == 0 || stores[0] == nil {
			return e, harness.ErrInvalidInput
		}
		return s.appendModelImageEvent(ctx, e, stores[0])
	}
	if isToolEvent(e.Kind) {
		return s.appendToolEvent(ctx, e, stores...)
	}
	if attempt, ok := ctx.Value(executionAttemptKey{}).(*executionAttempt); ok {
		var saved harness.RunEvent
		err := withExecutionTransaction(ctx, s, func(tx *sql.Tx) error {
			if _, err := checkExecutionLease(ctx, tx, attempt.lease); err != nil {
				return err
			}
			// Native orchestration without a permission receipt starts here.
			if (e.Kind == "subagent_start" || e.Kind == "background_wait_start") && e.PermissionTrace != nil && interaction.SteeringFenced(ctx) {
				if pending, err := pendingSteering(ctx, tx, e.SessionID, e.RunID); err != nil {
					return err
				} else if pending {
					return interaction.ErrSteered
				}
			}
			var err error
			saved, err = appendEventTx(ctx, tx, e)
			return err
		})
		return saved, err
	}
	if attempt, ok := ctx.Value(backgroundInteractionAttemptKey{}).(*BackgroundInteractionAttempt); ok {
		var saved harness.RunEvent
		err := withExecutionTransaction(ctx, s, func(tx *sql.Tx) error {
			if err := attempt.check(ctx, tx, true); err != nil {
				return err
			}
			var err error
			saved, err = appendEventTx(ctx, tx, e)
			return err
		})
		return saved, err
	}
	if auditDelegationEvent(e.Kind) {
		var saved harness.RunEvent
		err := withExecutionTransaction(ctx, s, func(tx *sql.Tx) error {
			var err error
			saved, err = appendEventTx(ctx, tx, e)
			return err
		})
		return saved, err
	}
	data, err := json.Marshal(e)
	if err != nil {
		return e, err
	}
	r, err := s.db.ExecContext(ctx, `INSERT INTO harness_events(session_id,run_id,event) VALUES(?,?,?)`, e.SessionID, e.RunID, data)
	if err != nil {
		return e, err
	}
	e.Sequence, err = r.LastInsertId()
	return e, err
}
func (s *Store) History(ctx context.Context, id string) ([]harness.RunEvent, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT sequence,event FROM harness_events e WHERE session_id=? AND NOT EXISTS(SELECT 1 FROM harness_conversation_hidden_events h WHERE h.session_id=e.session_id AND e.sequence BETWEEN h.first_sequence AND h.last_sequence) ORDER BY sequence`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var events []harness.RunEvent
	for rows.Next() {
		var seq int64
		var data []byte
		if err = rows.Scan(&seq, &data); err != nil {
			return nil, err
		}
		var e harness.RunEvent
		if err = json.Unmarshal(data, &e); err != nil {
			return nil, err
		}
		e.Sequence = seq
		events = append(events, e)
	}
	return events, rows.Err()
}
func (s *Store) Finish(ctx context.Context, id, reason string, runErr error, scopes ...budget.Scope) error {
	status := "completed"
	detail := ""
	if reason == "cancelled" {
		status = "cancelled"
	}
	if runErr != nil {
		status = "failed"
		detail = runErr.Error()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if s.BudgetLedger != nil {
		if len(scopes) != 1 || scopes[0].MemberID != id {
			return fmt.Errorf("%w: run budget scope is required", harness.ErrInvalidInput)
		}
		outcome := budget.Outcome(status)
		if err = s.BudgetLedger.EndAttemptTx(ctx, tx, scopes[0], outcome); err != nil {
			return err
		}
	}
	if err = settleOpenReceipts(ctx, tx, id, "run ended without a final tool receipt"); err != nil {
		return err
	}
	now := timestamp()
	if _, err = tx.ExecContext(ctx, `UPDATE harness_runs SET status=?,stop_reason=?,error=?,updated_at=? WHERE id=?`, status, reason, detail, now, id); err != nil {
		return err
	}
	if err = rejectPendingSteeringTx(ctx, tx, id, "execution_ended"); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE harness_sessions SET updated_at=? WHERE id=(SELECT session_id FROM harness_runs WHERE id=?)`, now, id); err != nil {
		return err
	}
	if status == "completed" {
		if s.CaptureSkillOracle != nil {
			if err = s.capturePersonalOracle(ctx, tx, id); err != nil {
				return err
			}
		}
		if err = captureConversationTurnTx(ctx, tx, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}
func (s *Store) Approval(ctx context.Context, p harness.PermissionRequest) error {
	if err := s.validateReceiptPermission(ctx, p); err != nil {
		return err
	}
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO harness_approvals VALUES(?,?,?,?,?,?)`, p.ID, p.SessionID, p.RunID, data, "pending", timestamp())
	return err
}
func (s *Store) Decide(ctx context.Context, id string, d harness.PermissionDecision) error {
	_, err := s.db.ExecContext(ctx, `UPDATE harness_approvals SET decision=?,updated_at=? WHERE id=?`, d, timestamp(), id)
	return err
}

// ReconcileInterrupted never blindly replays model turns or external effects.
// It preserves the accepted input and failure evidence for the next user turn.
func (s *Store) ReconcileInterrupted(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	recovered, err := s.RecoverExecutionsTx(ctx, tx)
	if err != nil {
		return err
	}
	if s.BudgetLedger != nil {
		for _, recovery := range recovered {
			if !recovery.AttemptWasRunning || recovery.Status != harness.ExecutionWaitingInput {
				continue
			}
			var unresolved int
			var state string
			if err = tx.QueryRowContext(ctx, `SELECT state,(SELECT count(*) FROM budget_reservations WHERE attempt_id=? AND state IN ('reserved','dispatched','unknown')) FROM budget_attempts WHERE id=?`, recovery.Scope.AttemptID, recovery.Scope.AttemptID).Scan(&state, &unresolved); err != nil {
				return err
			}
			if state == "active" && unresolved == 0 {
				err = s.BudgetLedger.EndAttemptTx(ctx, tx, recovery.Scope, budget.OutcomeWaitingInput)
				if err == nil {
					continue
				}
				// A valid checkpoint can outlive the budget lease while the
				// process is down. Quarantine that attempt and allow startup.
				if !errors.Is(err, budget.ErrUnknown) {
					return err
				}
				if err = s.BudgetLedger.EndAttemptTx(ctx, tx, recovery.Scope, budget.OutcomeInterrupted); err != nil {
					return err
				}
			}
			if err = s.blockRecoveredExecutionTx(ctx, tx, recovery.Scope); err != nil {
				return err
			}
		}
		if err = s.BudgetLedger.ReconcileInterruptedTx(ctx, tx); err != nil {
			return err
		}
	}
	if err = settleOpenReceipts(ctx, tx, "", "process stopped before a final tool receipt"); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE harness_runs SET status='failed',stop_reason='interrupted',error='process stopped before final run receipt',updated_at=? WHERE status='running'`, timestamp())
	if err != nil {
		return fmt.Errorf("reconcile runs: %w", err)
	}
	_, err = tx.ExecContext(ctx, `UPDATE harness_approvals SET decision='cancelled',updated_at=? WHERE decision='pending'`, timestamp())
	if err != nil {
		return err
	}
	var hasAgentAttempts bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='harness_agent_attempts')`).Scan(&hasAgentAttempts); err != nil {
		return err
	}
	if hasAgentAttempts {
		if _, err = tx.ExecContext(ctx, `UPDATE harness_agent_attempts SET state='interrupted' WHERE state='active'`); err != nil {
			return err
		}
	}
	return tx.Commit()
}
