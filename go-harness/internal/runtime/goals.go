package runtime

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

func migrateGoals(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS harness_goals (
 session_id TEXT PRIMARY KEY REFERENCES harness_sessions(id) ON DELETE CASCADE,
 id TEXT NOT NULL, objective TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS harness_goal_runs (
 run_id TEXT PRIMARY KEY REFERENCES harness_runs(id) ON DELETE CASCADE,
 session_id TEXT NOT NULL REFERENCES harness_sessions(id) ON DELETE CASCADE,
 goal_id TEXT NOT NULL, objective TEXT NOT NULL, continuations INTEGER NOT NULL DEFAULT 0,
 progress TEXT NOT NULL DEFAULT '', evaluation BLOB);
CREATE INDEX IF NOT EXISTS harness_goal_runs_goal ON harness_goal_runs(session_id,goal_id);`)
	return err
}

func (s *Store) Goal(ctx context.Context, session string) (*harness.Goal, error) {
	var g harness.Goal
	err := s.db.QueryRowContext(ctx, `SELECT id,objective FROM harness_goals WHERE session_id=?`, session).Scan(&g.ID, &g.Objective)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	g.Status = "active"
	var complete bool
	err = s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM harness_goal_runs g JOIN harness_runs r ON r.id=g.run_id WHERE g.session_id=? AND g.goal_id=? AND r.status='completed' AND r.stop_reason='end_turn' AND json_extract(g.evaluation,'$.status')='achieved' AND NOT EXISTS(SELECT 1 FROM harness_tool_receipts t WHERE t.run_id=r.id AND (t.state='pending' OR `+unsettledReceiptSQL("t")+`)))`, session, g.ID).Scan(&complete)
	if complete {
		g.Status = "achieved"
	}
	return &g, err
}

func (s *Store) GoalForRun(ctx context.Context, req harness.RunRequest) (*harness.GoalAttempt, error) {
	var a harness.GoalAttempt
	err := s.db.QueryRowContext(ctx, `SELECT goal_id,objective,continuations,progress FROM harness_goal_runs WHERE run_id=? AND session_id=?`, req.RunID, req.Session.ID).Scan(&a.Goal.ID, &a.Goal.Objective, &a.Continuations, &a.LastProgress)
	if err == nil {
		a.Goal.Status = "active"
		return &a, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	g, err := s.Goal(ctx, req.Session.ID)
	if err != nil || g == nil || g.Status != "active" {
		return nil, err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO harness_goal_runs(run_id,session_id,goal_id,objective) VALUES(?,?,?,?)`, req.RunID, req.Session.ID, g.ID, g.Objective)
	if err != nil {
		return nil, err
	}
	a.Goal = *g
	return &a, nil
}

// GoalReceipts intentionally excludes command text and results. Only the
// current run's visible model observations may supply text to the evaluator.
func (s *Store) GoalReceipts(ctx context.Context, req harness.RunRequest) (map[string]harness.ToolReceipt, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT tool_call_id, state,
 coalesce(json_extract(receipt,'$.toolName'),''), coalesce(json_extract(receipt,'$.argumentsDigest'),''),
 coalesce(json_extract(receipt,'$.agentRecoverable'),0), coalesce(json_extract(receipt,'$.failureCode'),''),
 coalesce(json_extract(receipt,'$.error'),'')<>'', coalesce(json_extract(receipt,'$.createdAt'),''),
 coalesce(json_extract(receipt,'$.updatedAt'),'') FROM harness_tool_receipts WHERE session_id=? AND run_id=?`, req.Session.ID, req.RunID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]harness.ToolReceipt)
	for rows.Next() {
		var r harness.ToolReceipt
		var failed bool
		var created, updated string
		if err := rows.Scan(&r.ToolCallID, &r.State, &r.ToolName, &r.ArgumentsDigest, &r.AgentRecoverable, &r.FailureCode, &failed, &created, &updated); err != nil {
			return nil, err
		}
		if failed {
			r.Error = "failed"
		}
		r.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
		r.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updated)
		out[r.ToolCallID] = r
	}
	return out, rows.Err()
}

func (s *Store) RecordGoalEvaluation(ctx context.Context, req harness.RunRequest, a harness.GoalAttempt, evaluation harness.GoalEvaluation, progress string, continued bool) error {
	// A processed tool error may precede a successful repair. Preserve the
	// failure's receipt while allowing the agent to evaluate later evidence.
	// Unfinished calls and errors never delivered as ToolResults still block.
	if continued || evaluation.Status == "achieved" {
		receipts, err := s.GoalReceipts(ctx, req)
		if err != nil {
			return err
		}
		if !harness.ValidGoalChecks(harness.GoalCriteria(a.Goal.Objective), evaluation, func(id string) bool { return receipts[id].CanVerifyGoal() }) ||
			!harness.GoalRecoveryVerified(receipts, evaluation) {
			return fmt.Errorf("%w: goal evaluation cannot override incomplete or failed tool receipts", harness.ErrReconciliationRequired)
		}
	}
	raw, err := json.Marshal(evaluation)
	if err != nil {
		return err
	}
	n := 0
	if continued {
		n = 1
	}
	r, err := s.db.ExecContext(ctx, `UPDATE harness_goal_runs SET evaluation=?,progress=?,continuations=continuations+? WHERE run_id=? AND session_id=? AND goal_id=? AND continuations=?`, raw, progress, n, req.RunID, req.Session.ID, a.Goal.ID, a.Continuations)
	if err != nil {
		return err
	}
	rows, err := r.RowsAffected()
	if err == nil && rows != 1 {
		return harness.ErrExecutionConflict
	}
	return err
}

// This is parsed only from an entire user prompt, never from tool output or
// model-generated text. It remains under the normal foreground admission lease.
func (s *Service) goalCommand(ctx context.Context, id string, input []harness.Content, emit harness.EventHandler, submission *PromptSubmission) (bool, error) {
	if len(input) != 1 || input[0].Type != "text" {
		return false, nil
	}
	text := strings.TrimSpace(input[0].Text)
	if text != "/goal" && !strings.HasPrefix(text, "/goal ") && !strings.HasPrefix(text, "/goal\n") && !strings.HasPrefix(text, "/goal\r\n") {
		return false, nil
	}
	arg := strings.TrimSpace(strings.TrimPrefix(text, "/goal"))
	if arg != "" {
		if err := s.Store.requireNoWaitingExecution(ctx, id); err != nil {
			return true, err
		}
		if !utf8.ValidString(arg) || len(arg) > 8192 {
			return true, fmt.Errorf("%w: goal must be UTF-8 and at most 8192 bytes", harness.ErrInvalidInput)
		}
		if len(harness.GoalCriteria(arg)) > harness.MaxAcceptanceCriteria {
			return true, fmt.Errorf("%w: at most %d goal checks", harness.ErrInvalidInput, harness.MaxAcceptanceCriteria)
		}
	}
	var runID string
	if arg != "" || submission != nil {
		err := withExecutionTransaction(ctx, s.Store, func(tx *sql.Tx) error {
			if submission != nil {
				runID = NewID()
				if err := submission.record(ctx, tx, id, runID); err != nil {
					return err
				}
				event, err := appendEventTx(ctx, tx, submission.userEvent(id, runID, input))
				if err != nil {
					return err
				}
				submission.sequence = event.Sequence
			}
			switch arg {
			case "":
				return nil
			case "clear":
				_, err := tx.ExecContext(ctx, `DELETE FROM harness_goals WHERE session_id=?`, id)
				return err
			default:
				_, err := tx.ExecContext(ctx, `INSERT INTO harness_goals(session_id,id,objective) VALUES(?,?,?) ON CONFLICT(session_id) DO UPDATE SET id=excluded.id,objective=excluded.objective`, id, NewID(), arg)
				return err
			}
		})
		if err != nil {
			return true, err
		}
		if err = submission.notify(ctx, runID, false); err != nil {
			return true, err
		}
	}
	g, err := s.Store.Goal(ctx, id)
	if err != nil {
		return true, err
	}
	message := "No active goal. Use /goal <objective> to set one; /goal clear to remove it."
	if g != nil {
		message = fmt.Sprintf("Goal (%s): %s\nThe next prompt will use this objective. Evaluation is evidence-based but not a correctness guarantee; normal permission and budget limits still apply.", g.Status, g.Objective)
		if items := harness.GoalCriteria(g.Objective); len(items) > 0 {
			message += "\nAcceptance checks require verified tool results:"
			for _, item := range items {
				message += "\n" + item.ID + " " + item.Text
			}
		}
	}
	e, err := s.Store.Append(ctx, harness.RunEvent{SessionID: id, RunID: runID, Kind: "text_delta", Text: message}, nil)
	if err == nil && emit != nil {
		err = emit(ctx, e)
	}
	return true, err
}
