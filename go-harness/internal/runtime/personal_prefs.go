package runtime

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

const personalPrefsKey = "personal.prefs.v1"

const (
	CompletionReportCardOnly     = "card_only"
	CompletionReportBriefSummary = "brief_summary"
)

// PersonalPreferences stores user-controlled Bot behavior switches.
type PersonalPreferences struct {
	Revision         int64  `json:"revision"`
	CompletionReport string `json:"completion_report"`
	BusySideReply    bool   `json:"busy_side_reply"`
}

func defaultPersonalPrefs() PersonalPreferences {
	return PersonalPreferences{
		CompletionReport: CompletionReportCardOnly,
		BusySideReply:    false,
	}
}

func readPersonalPrefsTx(ctx context.Context, tx *sql.Tx) (PersonalPreferences, error) {
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT value FROM harness_node_meta WHERE key=?`, personalPrefsKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return defaultPersonalPrefs(), nil
	}
	if err != nil {
		return PersonalPreferences{}, err
	}
	prefs := defaultPersonalPrefs()
	if json.Unmarshal([]byte(raw), &prefs) != nil {
		return defaultPersonalPrefs(), nil
	}
	if prefs.CompletionReport != CompletionReportCardOnly && prefs.CompletionReport != CompletionReportBriefSummary {
		prefs.CompletionReport = CompletionReportCardOnly
	}
	return prefs, nil
}

// PersonalPrefs reads the current Bot preferences without starting any work.
func (s *Store) PersonalPrefs(ctx context.Context) (PersonalPreferences, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return PersonalPreferences{}, err
	}
	defer tx.Rollback()
	return readPersonalPrefsTx(ctx, tx)
}

type PersonalPrefsPatch struct {
	CompletionReport *string
	BusySideReply    *bool
}

// UpdatePersonalPrefs updates Bot preferences under optimistic concurrency
// when expectedRevision >= 0.
func (s *Store) UpdatePersonalPrefs(ctx context.Context, patch PersonalPrefsPatch, expectedRevision int64) (PersonalPreferences, error) {
	if patch.CompletionReport != nil && *patch.CompletionReport != CompletionReportCardOnly && *patch.CompletionReport != CompletionReportBriefSummary {
		return PersonalPreferences{}, harness.ErrInvalidInput
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return PersonalPreferences{}, err
	}
	defer tx.Rollback()
	prefs, err := readPersonalPrefsTx(ctx, tx)
	if err != nil {
		return PersonalPreferences{}, err
	}
	if expectedRevision >= 0 && prefs.Revision != expectedRevision {
		return PersonalPreferences{}, ErrHomeChanged
	}
	if patch.CompletionReport != nil {
		prefs.CompletionReport = *patch.CompletionReport
	}
	if patch.BusySideReply != nil {
		prefs.BusySideReply = *patch.BusySideReply
	}
	prefs.Revision++
	raw, err := json.Marshal(prefs)
	if err != nil {
		return PersonalPreferences{}, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO harness_node_meta(key,value) VALUES(?,?)`, personalPrefsKey, string(raw)); err != nil {
		return PersonalPreferences{}, err
	}
	return prefs, tx.Commit()
}
