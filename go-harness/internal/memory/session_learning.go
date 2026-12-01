package memory

import "context"

func sessionLearningEnabled(ctx context.Context, q sourceQuery, sessionID string) (bool, error) {
	var enabled bool
	err := q.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM memory_session_learning_paused WHERE session_id=?)`, sessionID).Scan(&enabled)
	return enabled, err
}

func (s *Store) SessionLearningEnabled(ctx context.Context, sessionID string) (bool, error) {
	return sessionLearningEnabled(ctx, s.db, sessionID)
}

// This preference is sampled in the same transaction that accepts each input.
// Retrieval and explicit writes use independent controls.
func (s *Store) SetSessionLearning(ctx context.Context, sessionID string, enabled bool) error {
	if enabled {
		_, err := s.db.ExecContext(ctx, "DELETE FROM memory_session_learning_paused WHERE session_id=?", sessionID)
		return err
	}
	_, err := s.db.ExecContext(ctx, "INSERT INTO memory_session_learning_paused(session_id) VALUES(?) ON CONFLICT(session_id) DO NOTHING", sessionID)
	return err
}
