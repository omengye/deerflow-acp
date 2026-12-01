package memory

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

// PreviousAssistantMemoryText resolves only the immediately preceding visible
// turn. A failed, interrupted, or rewound turn cannot authorize using an older
// answer. The caller separately verifies the current user's explicit request.
func (s *Store) PreviousAssistantMemoryText(ctx context.Context, m InputSnapshot) (string, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	return previousAssistantText(ctx, tx, m)
}

func previousAssistantText(ctx context.Context, tx *sql.Tx, m InputSnapshot) (string, error) {
	var run, status, stop string
	err := tx.QueryRowContext(ctx, `SELECT e.run_id,r.status,r.stop_reason FROM harness_events e
 JOIN harness_runs r ON r.id=e.run_id AND r.session_id=e.session_id
 WHERE e.session_id=? AND e.sequence<? AND json_extract(CAST(e.event AS TEXT),'$.kind')='user_message'
 AND NOT EXISTS(SELECT 1 FROM harness_conversation_hidden_events h WHERE h.session_id=e.session_id AND e.sequence BETWEEN h.first_sequence AND h.last_sequence)
 ORDER BY e.sequence DESC LIMIT 1`, m.SessionID, m.Sequence).Scan(&run, &status, &stop)
	if errors.Is(err, sql.ErrNoRows) {
		return "", harness.ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if run == m.RunID || status != "completed" || stop != "end_turn" {
		return "", harness.ErrNotFound
	}
	// Read backwards from the final answer, stopping before any earlier
	// commentary that accompanied a tool call. Never use tool or reasoning text.
	rows, err := tx.QueryContext(ctx, `SELECT json_extract(CAST(e.event AS TEXT),'$.kind'),
 COALESCE(json_extract(CAST(e.event AS TEXT),'$.text'),'') FROM harness_events e
 WHERE e.run_id=? AND e.session_id=? AND e.sequence<?
 AND COALESCE(json_extract(CAST(e.event AS TEXT),'$.agentName'),'') IN ('','deerflow')
 AND json_extract(CAST(e.event AS TEXT),'$.kind') IN ('text_delta','tool_start','tool_end','user_message')
 AND NOT EXISTS(SELECT 1 FROM harness_conversation_hidden_events h WHERE h.session_id=e.session_id AND e.sequence BETWEEN h.first_sequence AND h.last_sequence)
 ORDER BY e.sequence DESC`, run, m.SessionID, m.Sequence)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var parts []string
	size := 0
	for rows.Next() {
		var kind, part string
		if err = rows.Scan(&kind, &part); err != nil {
			return "", err
		}
		if kind != "text_delta" {
			break
		}
		size += len(part)
		if size > 128*1024 {
			return "", harness.ErrInvalidInput
		}
		if part != "" {
			parts = append(parts, part)
		}
	}
	if err = rows.Err(); err != nil {
		return "", err
	}
	var result strings.Builder
	result.Grow(size)
	for i := len(parts) - 1; i >= 0; i-- {
		result.WriteString(parts[i])
	}
	if strings.TrimSpace(result.String()) == "" {
		return "", harness.ErrNotFound
	}
	return result.String(), nil
}
