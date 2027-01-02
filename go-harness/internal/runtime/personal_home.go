package runtime

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/session"
)

const personalHomeKey = "personal.home.v1"
const homeHistoryLimit = 50

var ErrHomeChanged = errors.New("personal home changed")

// Only the reference is persistent. Eligibility can change after binding.
type PersonalHome struct {
	TodaySupported bool          `json:"today_supported,omitempty"`
	Revision       int64         `json:"revision"`
	MainSessionID  string        `json:"main_session_id,omitempty"`
	MainOrigin     string        `json:"main_origin,omitempty"`
	PastSessions   []PastSession `json:"past_sessions"`
	Unused         *bool         `json:"unused,omitempty"`
	State          string        `json:"state,omitempty"`
	Session        *HomeSession  `json:"session,omitempty"`
}

type PastSession struct {
	SessionID string       `json:"session_id"`
	EndedAt   string       `json:"ended_at"`
	Session   *HomeSession `json:"session,omitempty"`
}

// HomeSession is read from the foreground row, never copied into node metadata.
// A desktop without a local record must not guess its workspace or permissions.
type HomeSession struct {
	CWD          string `json:"cwd"`
	CreatedAt    string `json:"created_at,omitempty"`
	UpdatedAt    string `json:"updated_at,omitempty"`
	Title        string `json:"title"`
	ApprovalMode string `json:"approval_mode"`
	Model        string `json:"model,omitempty"`
	Mode         string `json:"mode,omitempty"`
	Subagents    *bool  `json:"subagents,omitempty"`
}

func readHomeTx(ctx context.Context, tx *sql.Tx) (PersonalHome, error) {
	var raw string
	err := tx.QueryRowContext(ctx, "SELECT value FROM harness_node_meta WHERE key=?", personalHomeKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return PersonalHome{PastSessions: []PastSession{}}, nil
	}
	if err != nil {
		return PersonalHome{}, err
	}
	var home PersonalHome
	if json.Unmarshal([]byte(raw), &home) != nil || home.Revision <= 0 || home.State != "" || home.Session != nil || home.Unused != nil || len(home.PastSessions) > homeHistoryLimit {
		return PersonalHome{State: "unavailable", PastSessions: []PastSession{}}, nil
	}
	if home.MainSessionID != "" && home.MainOrigin != "bot" {
		home.MainOrigin = "local"
	}
	if home.PastSessions == nil {
		home.PastSessions = []PastSession{}
	}
	return home, nil
}

// Drop only the old shortcut. Missing origin was the original local format.
func migratePersonalHome(ctx context.Context, tx *sql.Tx) error {
	home, err := readHomeTx(ctx, tx)
	if err != nil || home.State != "" || home.MainOrigin != "local" {
		return err
	}
	home.MainSessionID, home.MainOrigin = "", ""
	return writeHomeTx(ctx, tx, &home)
}

// Called with references only, before resolving any display metadata.
func writeHomeTx(ctx context.Context, tx *sql.Tx, home *PersonalHome) error {
	home.Revision++
	home.State = ""
	raw, err := json.Marshal(home)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT OR REPLACE INTO harness_node_meta(key,value) VALUES(?,?)", personalHomeKey, string(raw))
	return err
}

func resolveHomeTx(ctx context.Context, tx *sql.Tx, home *PersonalHome) error {
	home.TodaySupported = true
	ids := []string{home.MainSessionID}
	for _, ref := range home.PastSessions {
		ids = append(ids, ref.SessionID)
	}
	home.State = "unset"
	if home.MainSessionID != "" {
		home.State = "unavailable"
	} else if len(home.PastSessions) == 0 {
		return nil
	}
	tables, err := sessionTables(ctx, tx)
	if err != nil {
		return err
	}
	// Inputs, pending execution and reviews all reference harness_runs.
	unused := `NOT EXISTS(SELECT 1 FROM harness_runs WHERE session_id=s.id)
		AND NOT EXISTS(SELECT 1 FROM harness_events WHERE session_id=s.id)
		AND NOT EXISTS(SELECT 1 FROM harness_approvals WHERE session_id=s.id)`
	if tables["eino_session_events"] {
		unused += " AND NOT EXISTS(SELECT 1 FROM eino_session_events WHERE session_id=s.id)"
	}
	if tables["events"] && tables["harness_session_engines"] {
		unused += " AND NOT EXISTS(SELECT 1 FROM harness_session_engines b JOIN events e ON e.app_name=b.app_name AND e.user_id=b.user_id AND e.session_id=b.native_session_id WHERE b.session_id=s.id AND b.engine='adk')"
	}
	// Batch only the referenced IDs and require an actual config row.
	query := `SELECT s.id,s.archived_at,c.approval_mode,c.role_config,s.cwd,s.title,s.model,s.mode,c.subagents,s.created_at,s.updated_at,
		CASE WHEN s.id=? THEN ` + unused + ` ELSE 0 END
		FROM harness_sessions s JOIN harness_session_configs c ON c.session_id=s.id
		WHERE s.id IN (SELECT value FROM json_each(?))`
	// Older channel and scheduler sessions can predate AutomationScope.
	// Explicitly Bot-bridged channel rows (bot_bridged=1) share the Bot topic
	// and must not disqualify it from PersonalHome.
	for _, source := range []string{"harness_background_specs", "harness_channel_threads", "harness_channel_messages", "harness_channel_runs", "harness_schedule_occurrences"} {
		if !tables[source] {
			continue
		}
		column := "session_id"
		if source == "harness_background_specs" {
			column = "child_session_id"
		}
		extra := ""
		if source == "harness_channel_messages" || source == "harness_channel_runs" {
			var hasBridged bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_table_info('"+source+"') WHERE name='bot_bridged')").Scan(&hasBridged); err != nil {
				return err
			}
			if hasBridged {
				extra = " AND bot_bridged=0"
			}
		}
		query += " AND NOT EXISTS(SELECT 1 FROM " + source + " WHERE " + column + "=s.id" + extra + ")"
	}
	raw, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, query, home.MainSessionID, string(raw))
	if err != nil {
		return err
	}
	defer rows.Close()
	available := make(map[string]*HomeSession)
	for rows.Next() {
		var x harness.Session
		var archived, selection, created, updated string
		var subagents, empty bool
		if err := rows.Scan(&x.ID, &archived, &x.ApprovalMode, &selection, &x.CWD, &x.Title, &x.Model, &x.Mode, &subagents, &created, &updated, &empty); err != nil {
			return err
		}
		if x.CWD == "" || selection == "null" || json.Unmarshal([]byte(selection), &x.SessionSelection) != nil || x.TeamControlled() ||
			x.AutomationScope != "" || !x.UsesSessionApproval() || x.IsReadOnly() {
			continue
		}
		if archived != "" {
			if x.ID == home.MainSessionID {
				home.State = "archived"
			}
			continue
		}
		sub := subagents
		session := &HomeSession{CWD: x.CWD, Title: x.Title, ApprovalMode: x.ApprovalMode, Model: x.Model, Mode: x.Mode, Subagents: &sub, CreatedAt: created, UpdatedAt: updated}
		if x.ID == home.MainSessionID {
			home.State, home.Session, home.Unused = "ready", session, &empty
		} else {
			available[x.ID] = session
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if home.State != "ready" {
		home.MainSessionID, home.MainOrigin = "", ""
	}
	visible := home.PastSessions[:0]
	for _, ref := range home.PastSessions {
		if ref.Session = available[ref.SessionID]; ref.Session != nil {
			visible = append(visible, ref)
			delete(available, ref.SessionID)
		}
	}
	home.PastSessions = visible
	return nil
}

// PersonalHome resolves a reference without loading, attaching or waking the session.
func (s *Store) PersonalHome(ctx context.Context) (PersonalHome, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return PersonalHome{}, err
	}
	defer tx.Rollback()
	home, err := readHomeTx(ctx, tx)
	if err != nil || home.State != "" {
		return home, err
	}
	err = resolveHomeTx(ctx, tx, &home)
	return home, err
}

func personalHomeMainIDTx(ctx context.Context, tx *sql.Tx) (string, error) {
	tables, err := sessionTables(ctx, tx)
	if err != nil || !tables["harness_node_meta"] {
		return "", err
	}
	home, err := readHomeTx(ctx, tx)
	if err != nil || home.State != "" {
		return "", err
	}
	return home.MainSessionID, nil
}

func (s *Store) personalHomeMainID(ctx context.Context) (string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	return personalHomeMainIDTx(ctx, tx)
}

// IsPersonalHomeMain reports whether id is currently bound as the Bot main
// session without loading or attaching the session.
func (s *Store) IsPersonalHomeMain(ctx context.Context, id string) (bool, error) {
	if id == "" {
		return false, nil
	}
	mainID, err := s.personalHomeMainID(ctx)
	return mainID != "" && mainID == id, err
}

// RestorePersonalHome unarchives the currently bound Bot main session when its
// resolved state is archived, bumping revision so all clients resync.
func (s *Store) RestorePersonalHome(ctx context.Context, expected int64) (PersonalHome, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return PersonalHome{}, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "UPDATE harness_node_meta SET value=value WHERE key=?", personalHomeKey); err != nil {
		return PersonalHome{}, err
	}
	stored, err := readHomeTx(ctx, tx)
	if err != nil {
		return PersonalHome{}, err
	}
	if expected != stored.Revision {
		return PersonalHome{}, ErrHomeChanged
	}
	if stored.State != "" || stored.MainSessionID == "" {
		return PersonalHome{}, harness.ErrInvalidInput
	}
	check := stored
	if err = resolveHomeTx(ctx, tx, &check); err != nil {
		return PersonalHome{}, err
	}
	if check.State != "archived" {
		return PersonalHome{}, harness.ErrInvalidInput
	}
	if _, err = tx.ExecContext(ctx, `UPDATE harness_sessions SET closed_at='',archived_at='',updated_at=? WHERE id=?`, timestamp(), stored.MainSessionID); err != nil {
		return PersonalHome{}, err
	}
	if err = writeHomeTx(ctx, tx, &stored); err != nil {
		return PersonalHome{}, err
	}
	if err = resolveHomeTx(ctx, tx, &stored); err != nil {
		return PersonalHome{}, err
	}
	if stored.State != "ready" {
		return PersonalHome{}, harness.ErrInvalidInput
	}
	return stored, tx.Commit()
}

// Allocate the session in the same transaction as the topic switch. The
// client supplies a workspace, never an existing local session ID.
func (s *Service) NewPersonalTopic(ctx context.Context, cwd, approval string, expected int64) (PersonalHome, error) {
	if !harness.ValidApproval(approval) {
		return PersonalHome{}, harness.ErrInvalidInput
	}
	cwd, err := session.NormalizeWorkspace(cwd)
	if err != nil {
		return PersonalHome{}, err
	}
	model := s.currentModels().DefaultModel
	return s.Store.changePersonalTopic(ctx, expected, func(tx *sql.Tx, h *PersonalHome) (string, error) {
		x, err := s.Store.createSessionTx(ctx, tx, cwd, model)
		if err != nil {
			return "", err
		}
		x.ApprovalMode = approval
		x.Subagents = s.Settings.EnableSubagents && s.Settings.DefaultSubagents
		x.ConfigVersion = 1
		return x.ID, saveSessionConfigTx(ctx, tx, x)
	})
}

func requirePastTopic(ctx context.Context, tx *sql.Tx, id string, expected int64) error {
	h, err := readHomeTx(ctx, tx)
	if err != nil {
		return err
	}
	if h.Revision != expected {
		return ErrHomeChanged
	}
	if h.State != "" || id == "" || h.MainSessionID == id {
		return harness.ErrInvalidInput
	}
	if err = resolveHomeTx(ctx, tx, &h); err != nil {
		return err
	}
	for _, p := range h.PastSessions {
		if p.SessionID == id {
			return nil
		}
	}
	return harness.ErrInvalidInput
}

func (s *Store) ResumePersonalTopic(ctx context.Context, id string, expected int64) (PersonalHome, error) {
	return s.changePersonalTopic(ctx, expected, func(tx *sql.Tx, h *PersonalHome) (string, error) {
		return id, requirePastTopic(ctx, tx, id, expected)
	})
}

func (s *Store) RenamePersonalTopic(ctx context.Context, id, title string, expected int64) (PersonalHome, error) {
	title = strings.TrimSpace(title)
	if title == "" || utf8.RuneCountInString(title) > 256 || strings.IndexFunc(title, unicode.IsControl) >= 0 {
		return PersonalHome{}, harness.ErrInvalidInput
	}
	return s.changePersonalTopic(ctx, expected, func(tx *sql.Tx, h *PersonalHome) (string, error) {
		if err := requirePastTopic(ctx, tx, id, expected); err != nil {
			return "", err
		}
		_, err := tx.ExecContext(ctx, "UPDATE harness_sessions SET title=? WHERE id=?", title, id)
		return h.MainSessionID, err
	})
}

// Serialize membership checks, creation/rename and history changes.
func (s *Store) changePersonalTopic(ctx context.Context, expected int64, change func(*sql.Tx, *PersonalHome) (string, error)) (PersonalHome, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return PersonalHome{}, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "UPDATE harness_node_meta SET value=value WHERE key=?", personalHomeKey); err != nil {
		return PersonalHome{}, err
	}
	home, err := readHomeTx(ctx, tx)
	if err != nil {
		return PersonalHome{}, err
	}
	if home.Revision != expected {
		return PersonalHome{}, ErrHomeChanged
	}
	if home.State != "" {
		return PersonalHome{}, harness.ErrInvalidInput
	}
	id, err := change(tx, &home)
	if err != nil {
		return PersonalHome{}, err
	}
	switching := id != home.MainSessionID
	if switching {
		past := make([]PastSession, 0, len(home.PastSessions)+1)
		if home.MainSessionID != "" && home.MainOrigin == "bot" {
			past = append(past, PastSession{SessionID: home.MainSessionID, EndedAt: timestamp()})
		}
		for _, ref := range home.PastSessions {
			if ref.SessionID != id && ref.SessionID != home.MainSessionID && len(past) < homeHistoryLimit {
				past = append(past, ref)
			}
		}
		home.MainSessionID, home.MainOrigin, home.PastSessions = id, "bot", past
	}
	if err = writeHomeTx(ctx, tx, &home); err != nil {
		return PersonalHome{}, err
	}
	if err = resolveHomeTx(ctx, tx, &home); err != nil {
		return PersonalHome{}, err
	}
	if switching && home.State != "ready" {
		return PersonalHome{}, harness.ErrInvalidInput
	}
	return home, tx.Commit()
}
