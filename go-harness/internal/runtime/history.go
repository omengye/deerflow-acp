package runtime

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/session"
)

const maxHistoryPageBytes = 2 << 20

type historyCursor struct {
	Version int    `json:"v"`
	Session string `json:"s"`
	After   int64  `json:"a"`
	Through int64  `json:"t"`
}

// SyncSession reads an already-attached session without taking its foreground
// lease or replacing its tools. Replay is bounded by an immutable sequence
// so a still-running model cannot extend the snapshot or duplicate new chunks.
func (s *Service) SyncSession(ctx context.Context, owner, id, cwd string, replay bool, emit harness.EventHandler) (harness.Session, int64, error) {
	return s.SyncSessionTail(ctx, owner, id, cwd, replay, 0, emit)
}

func (s *Service) SyncSessionTail(ctx context.Context, owner, id, cwd string, replay bool, tailTurns int, emit harness.EventHandler) (harness.Session, int64, error) {
	if err := s.Coordinator.Authorize(id, owner); err != nil {
		return harness.Session{}, 0, err
	}
	x, err := s.Store.Session(ctx, id)
	if err != nil {
		return x, 0, err
	}
	normalized, err := session.NormalizeWorkspace(cwd)
	if err != nil {
		return x, 0, err
	}
	if !session.SameWorkspace(x.CWD, normalized) {
		return x, 0, fmt.Errorf("%w: session workspace cannot be changed", harness.ErrInvalidInput)
	}
	if !replay {
		return x, 0, nil
	}
	cursor, through, err := s.Store.initialHistoryCursor(ctx, id, tailTurns)
	if err != nil {
		return x, 0, err
	}
	for cursor != "" {
		if err := s.Coordinator.Authorize(id, owner); err != nil {
			return x, 0, err
		}
		page, err := s.Store.HistoryPage(ctx, id, cursor, 128)
		if err != nil {
			return x, 0, err
		}
		for _, event := range page.Events {
			if emit != nil {
				if err := emit(ctx, event); err != nil {
					return x, 0, err
				}
			}
		}
		cursor = page.NextCursor
	}
	return x, through, s.Coordinator.Authorize(id, owner)
}

func (s *Store) initialHistoryCursor(ctx context.Context, id string, tailTurns int) (string, int64, error) {
	position := historyCursor{Version: 1, Session: id}
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(sequence),0) FROM harness_events WHERE session_id=?`, id).Scan(&position.Through); err != nil {
		return "", 0, err
	}
	if tailTurns > 0 {
		var hasTurns bool
		if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='harness_conversation_turns')`).Scan(&hasTurns); err != nil {
			return "", 0, err
		}
		if hasTurns {
			var after int64
			err := s.db.QueryRowContext(ctx, `SELECT event_sequence FROM harness_conversation_turns WHERE session_id=? AND active=1 ORDER BY ordinal DESC LIMIT 1 OFFSET ?`, id, tailTurns).Scan(&after)
			if err == nil && after > 0 && after <= position.Through {
				position.After = after
			}
		}
	}
	encoded, err := json.Marshal(position)
	if err != nil {
		return "", 0, err
	}
	return base64.RawURLEncoding.EncodeToString(encoded), position.Through, nil
}

// HistoryPage bounds row count and page memory; a single large immutable event
// is returned alone so it never becomes impossible to retrieve. The cursor is
// a read position, not authorization; Service checks current ownership.
func (s *Store) HistoryPage(ctx context.Context, id, cursor string, limit int) (harness.EventPage, error) {
	page := harness.EventPage{Events: make([]harness.RunEvent, 0)}
	if limit == 0 {
		limit = 128
	}
	if id == "" || limit < 1 || limit > 500 || len(cursor) > 1024 {
		return page, fmt.Errorf("%w: invalid history page", harness.ErrInvalidInput)
	}
	position := historyCursor{Version: 1, Session: id}
	if cursor == "" {
		if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(sequence),0) FROM harness_events WHERE session_id=?`, id).Scan(&position.Through); err != nil {
			return page, err
		}
	} else {
		position = historyCursor{}
		data, err := base64.RawURLEncoding.DecodeString(cursor)
		if err != nil || json.Unmarshal(data, &position) != nil || position.Version != 1 || position.Session != id || position.After < 0 || position.Through < position.After {
			return page, fmt.Errorf("%w: invalid history cursor", harness.ErrInvalidInput)
		}
	}
	rows, err := s.db.QueryContext(ctx, `SELECT e.sequence,e.event,COALESCE(r.created_at,''),
		CASE WHEN r.status IN ('completed','failed','cancelled') THEN r.updated_at ELSE '' END
		FROM harness_events e LEFT JOIN harness_runs r ON r.id=e.run_id AND r.session_id=e.session_id
		WHERE e.session_id=? AND e.sequence>? AND e.sequence<=? AND NOT EXISTS(
			SELECT 1 FROM harness_conversation_hidden_events h WHERE h.session_id=e.session_id
			AND e.sequence BETWEEN h.first_sequence AND h.last_sequence)
		ORDER BY e.sequence LIMIT ?`, id, position.After, position.Through, limit+1)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	bytesRead := 0
	for rows.Next() {
		var seq int64
		var data []byte
		var started, completed string
		if err = rows.Scan(&seq, &data, &started, &completed); err != nil {
			return page, err
		}
		if len(page.Events) == limit || (len(page.Events) > 0 && bytesRead+len(data) > maxHistoryPageBytes) {
			encoded, err := json.Marshal(position)
			if err != nil {
				return page, err
			}
			page.NextCursor = base64.RawURLEncoding.EncodeToString(encoded)
			break
		}
		var event harness.RunEvent
		if err = json.Unmarshal(data, &event); err != nil {
			return page, err
		}
		event.Sequence = seq
		if event.Kind == "user_message" {
			event.ReplayStartedAt, event.ReplayCompletedAt = started, completed
		}
		page.Events = append(page.Events, event)
		bytesRead += len(data)
		position.After = seq
	}
	return page, rows.Err()
}

func (s *Service) HistoryPage(ctx context.Context, owner, id, cursor string, limit int) (harness.EventPage, error) {
	ctx, release, err := s.Coordinator.Begin(ctx, id, owner)
	if err != nil {
		return harness.EventPage{}, err
	}
	defer release()
	return s.Store.HistoryPage(ctx, id, cursor, limit)
}
