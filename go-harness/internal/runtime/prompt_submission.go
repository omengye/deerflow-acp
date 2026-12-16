package runtime

import (
	"context"
	"database/sql"
	"errors"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

// PromptSubmission links a transport acknowledgement to the durable insertion
// of a user message. Only Key participates in idempotency checks.
type PromptSubmission struct {
	UserMessageID string
	Key           string
	Inserted      func(ctx context.Context, runID string, duplicate bool, sequence int64) error
	sequence      int64
}

func (p *PromptSubmission) userEvent(sessionID, runID string, input []harness.Content) harness.RunEvent {
	event := harness.RunEvent{SessionID: sessionID, RunID: runID, Kind: "user_message", Content: input}
	if p != nil {
		event.UserMessageID = p.UserMessageID
	}
	return event
}

func (p *PromptSubmission) record(ctx context.Context, tx *sql.Tx, sessionID, runID string) error {
	if p == nil || p.Key == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO harness_prompt_submissions(session_id,submission_key,run_id) VALUES(?,?,?)`, sessionID, p.Key, runID)
	return err
}

func (p *PromptSubmission) notify(ctx context.Context, runID string, duplicate bool) error {
	if p == nil || p.Inserted == nil {
		return nil
	}
	if duplicate {
		return p.Inserted(ctx, runID, true, 0)
	}
	return p.Inserted(ctx, runID, false, p.sequence)
}

// PromptRun also works while the attached session has a foreground operation.
func (s *Service) PromptRun(ctx context.Context, owner, sessionID, key string) (string, error) {
	if err := s.Coordinator.Authorize(sessionID, owner); err != nil {
		return "", err
	}
	var runID string
	err := s.Store.db.QueryRowContext(ctx, `SELECT run_id FROM harness_prompt_submissions WHERE session_id=? AND submission_key=?`, sessionID, key).Scan(&runID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return runID, err
}
