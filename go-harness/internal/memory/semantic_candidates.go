package memory

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

const semanticCandidateTTL = 24 * time.Hour
const semanticCandidateLimit = 32
const candidateColumns = "id,session_id,profile_id,run_id,input_id,scope_key,decision,source_sha,status,version,expires_at,receipt"

type candidateRow struct {
	SemanticCandidate
	scopeKey, sha string
}

type candidateScanner interface{ Scan(...any) error }

func readCandidate(row candidateScanner) (candidateRow, error) {
	var c candidateRow
	var raw, receipt []byte
	var expires int64
	err := row.Scan(&c.ID, &c.SessionID, &c.ProfileID, &c.RunID, &c.InputID, &c.scopeKey, &raw, &c.sha, &c.Status, &c.Version, &expires, &receipt)
	if err != nil {
		return c, err
	}
	c.ExpiresAt = time.Unix(expires, 0).UTC()
	if err = json.Unmarshal(raw, &c.Decision); err != nil {
		return c, err
	}
	if len(receipt) > 0 {
		err = json.Unmarshal(receipt, &c.Receipt)
	}
	return c, err
}

func semanticScopes(ctx context.Context, tx *sql.Tx, m InputSnapshot) ([]Scope, error) {
	var scopes []Scope
	for _, kind := range []ScopeKind{GlobalScope, WorkspaceScope} {
		st, ok := m.Scopes[kind]
		if !ok {
			continue
		}
		scope := Scope{kind: kind, key: st.Key}
		err := tx.QueryRowContext(ctx, "SELECT workspace,subject,agent FROM memory_scopes WHERE key=? AND kind=?", st.Key, string(kind)).Scan(&scope.workspace, &scope.subject, &scope.agent)
		if err != nil {
			return nil, err
		}
		scopes = append(scopes, scope)
	}
	return scopes, nil
}

func allowedSemanticScope(scopes []Scope, key string, kind ScopeKind) (Scope, bool) {
	for _, scope := range scopes {
		if scope.key == key && scope.kind == kind {
			return scope, true
		}
	}
	return Scope{}, false
}

// Re-check the bounded active set before serving previews or resolving a draft.
// A rewind, deletion or correction invalidates the preview as well as the write.
func refreshSemanticCandidates(ctx context.Context, tx *sql.Tx, session, profile string) error {
	_, err := tx.ExecContext(ctx, `UPDATE memory_semantic_candidates SET status='expired', version=version+1,decision=json_remove(CAST(decision AS TEXT),'$.content')
 WHERE session_id=? AND profile_id=? AND status='pending' AND expires_at<=?`, session, profile, time.Now().Unix())
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, "SELECT "+candidateColumns+" FROM memory_semantic_candidates WHERE session_id=? AND profile_id=? AND status='pending'", session, profile)
	if err != nil {
		return err
	}
	var pending []candidateRow
	for rows.Next() {
		c, err := readCandidate(rows)
		if err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, c := range pending {
		err := validatePendingSource(ctx, tx, c)
		if err == nil {
			continue
		}
		if !errors.Is(err, ErrSourceSuperseded) && !errors.Is(err, ErrVersionConflict) && !errors.Is(err, harness.ErrNotFound) &&
			!errors.Is(err, ErrSourceSnapshotMissing) && !errors.Is(err, harness.ErrPermissionDenied) && !errors.Is(err, harness.ErrInvalidInput) && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE memory_semantic_candidates SET status='conflict',version=version+1,decision=json_remove(CAST(decision AS TEXT),'$.content') WHERE id=? AND status='pending'`, c.ID); err != nil {
			return err
		}
	}
	return nil
}

func validatePendingSource(ctx context.Context, tx *sql.Tx, c candidateRow) error {
	m, err := semanticAuthority(ctx, tx, InputSnapshot{SessionID: c.SessionID, ProfileID: c.ProfileID, RunID: c.RunID, InputID: c.InputID})
	if err != nil {
		return err
	}
	scope := Scope{kind: c.Decision.Scope, key: c.scopeKey}
	if err = checkSemanticTarget(ctx, tx, m, scope, c.Decision); err != nil {
		return err
	}
	src, sha, err := semanticSource(ctx, tx, m, scope, &c.Decision)
	if err != nil {
		return err
	}
	if sha != c.sha {
		return ErrSourceSuperseded
	}
	if src.InputID != m.InputID {
		return checkSemanticTarget(ctx, tx, src, scope, c.Decision)
	}
	return nil
}

func listSemanticCandidatesTx(ctx context.Context, tx *sql.Tx, session, profile, input string, scopes []Scope) ([]SemanticCandidate, error) {
	if session == "" || profile == "" {
		return nil, harness.ErrPermissionDenied
	}
	if err := refreshSemanticCandidates(ctx, tx, session, profile); err != nil {
		return nil, err
	}
	query := "SELECT " + candidateColumns + " FROM memory_semantic_candidates WHERE session_id=? AND profile_id=?"
	args := []any{session, profile}
	if input == "" {
		query += " AND status='pending'"
	} else {
		query += " AND input_id=?"
		args = append(args, input)
	}
	rows, err := tx.QueryContext(ctx, query+" ORDER BY rowid,ordinal", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []SemanticCandidate{}
	for rows.Next() {
		c, err := readCandidate(rows)
		if err != nil {
			return nil, err
		}
		if _, ok := allowedSemanticScope(scopes, c.scopeKey, c.Decision.Scope); ok {
			result = append(result, c.SemanticCandidate)
		}
	}
	return result, rows.Err()
}

func (s *Store) ListManagedSemanticCandidates(ctx context.Context, session, profile string, scopes []Scope) ([]SemanticCandidate, error) {
	var result []SemanticCandidate
	err := transact(ctx, s.db, func(tx *sql.Tx) error {
		var err error
		result, err = listSemanticCandidatesTx(ctx, tx, session, profile, "", scopes)
		return err
	})
	return result, err
}

func (s *Store) GetManagedSemanticCandidate(ctx context.Context, session, profile string, scopes []Scope, id string) (SemanticCandidate, error) {
	var result SemanticCandidate
	err := transact(ctx, s.db, func(tx *sql.Tx) error {
		if err := refreshSemanticCandidates(ctx, tx, session, profile); err != nil {
			return err
		}
		c, err := readCandidate(tx.QueryRowContext(ctx, "SELECT "+candidateColumns+" FROM memory_semantic_candidates WHERE session_id=? AND profile_id=? AND id=?", session, profile, id))
		if errors.Is(err, sql.ErrNoRows) {
			return harness.ErrNotFound
		}
		if err != nil {
			return err
		}
		if _, ok := allowedSemanticScope(scopes, c.scopeKey, c.Decision.Scope); !ok {
			return harness.ErrNotFound
		}
		result = c.SemanticCandidate
		return nil
	})
	return result, err
}

func (s *Store) listInputCandidates(ctx context.Context, auth InputSnapshot, allPending bool) ([]SemanticCandidate, error) {
	var result []SemanticCandidate
	err := transact(ctx, s.db, func(tx *sql.Tx) error {
		m, err := semanticAuthority(ctx, tx, auth)
		if err != nil {
			return err
		}
		scopes, err := semanticScopes(ctx, tx, m)
		if err != nil {
			return err
		}
		input := m.InputID
		if allPending {
			input = ""
		}
		result, err = listSemanticCandidatesTx(ctx, tx, m.SessionID, m.ProfileID, input, scopes)
		return err
	})
	return result, err
}
func (s *Store) SemanticInputCandidates(ctx context.Context, auth InputSnapshot) ([]SemanticCandidate, error) {
	return s.listInputCandidates(ctx, auth, false)
}
func (s *Store) PendingSemanticCandidates(ctx context.Context, auth InputSnapshot) ([]SemanticCandidate, error) {
	return s.listInputCandidates(ctx, auth, true)
}

func (s *Store) ProposeSemantic(ctx context.Context, auth InputSnapshot, scope Scope, d SemanticDecision) (SemanticCandidate, error) {
	if scope.key == "" || auth.Scopes[scope.kind].Key != scope.key || d.Scope != "" && d.Scope != scope.kind {
		return SemanticCandidate{}, harness.ErrPermissionDenied
	}
	d.Scope = scope.kind
	rows, err := s.ProposeSemanticChoices(ctx, auth, []SemanticDecision{d})
	if err != nil {
		return SemanticCandidate{}, err
	}
	return rows[0], nil
}

func (s *Store) ProposeSemanticChoices(ctx context.Context, auth InputSnapshot, decisions []SemanticDecision) ([]SemanticCandidate, error) {
	var result []SemanticCandidate
	err := transact(ctx, s.db, func(tx *sql.Tx) error {
		m, err := semanticAuthority(ctx, tx, auth)
		if err != nil {
			return err
		}
		scopes, err := semanticScopes(ctx, tx, m)
		if err != nil {
			return err
		}
		prior, err := listSemanticCandidatesTx(ctx, tx, m.SessionID, m.ProfileID, m.InputID, scopes)
		if err != nil {
			return err
		}
		if len(prior) > 0 {
			result = prior
			return nil
		}
		if len(decisions) == 0 || len(decisions) > semanticCandidateLimit {
			return harness.ErrInvalidInput
		}
		state, err := semanticDisposition(ctx, tx, m)
		if err != nil {
			return err
		}
		if state != "" {
			return rejectWrite("input_decision_already_recorded")
		}
		var pending int
		err = tx.QueryRowContext(ctx, "SELECT count(*) FROM memory_semantic_candidates WHERE session_id=? AND profile_id=? AND status='pending'", m.SessionID, m.ProfileID).Scan(&pending)
		if err != nil {
			return err
		}
		if pending+len(decisions) > semanticCandidateLimit {
			return rejectWrite("pending_candidate_limit")
		}
		expires := time.Unix(time.Now().Add(semanticCandidateTTL).Unix(), 0).UTC()
		seen := map[string]bool{}
		for index, d := range decisions {
			scope, ok := allowedSemanticScope(scopes, m.Scopes[d.Scope].Key, d.Scope)
			if !ok {
				return harness.ErrPermissionDenied
			}
			d, err = normalizeSemantic(m, scope, d)
			if err != nil {
				return err
			}
			src, sha, err := semanticSource(ctx, tx, m, scope, &d)
			if err != nil {
				return err
			}
			if err = checkSemanticTarget(ctx, tx, src, scope, d); err != nil {
				return err
			}
			raw, err := json.Marshal(d)
			if err != nil {
				return err
			}
			if seen[string(raw)] {
				continue
			}
			seen[string(raw)] = true
			id := "proposal-" + OperationID(m.ProfileID, m.SessionID, m.RunID, m.InputID, fmt.Sprint(index))[7:]
			_, err = tx.ExecContext(ctx, `INSERT INTO memory_semantic_candidates(id,session_id,profile_id,run_id,input_id,scope_key,ordinal,decision,source_sha,status,version,expires_at) VALUES(?,?,?,?,?,?,?,?,?,'pending',1,?)`, id, m.SessionID, m.ProfileID, m.RunID, m.InputID, scope.key, index, raw, sha, expires.Unix())
			if err != nil {
				return err
			}
			result = append(result, SemanticCandidate{ID: id, Version: 1, Status: "pending", SessionID: m.SessionID, ProfileID: m.ProfileID, RunID: m.RunID, InputID: m.InputID, Decision: d, ExpiresAt: expires})
		}
		return markSemanticInput(ctx, tx, m, "proposed")
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (s *Store) ResolveManagedSemanticCandidate(ctx context.Context, session, profile string, scopes []Scope, id string, version int64, confirm bool) (SemanticCandidate, error) {
	return s.resolveCandidate(ctx, InputSnapshot{}, session, profile, scopes, id, version, confirm)
}
func (s *Store) ResolveSemanticCandidate(ctx context.Context, auth InputSnapshot, scope Scope, id string, confirm bool) (SemanticCandidate, error) {
	if auth.RunID == "" {
		return SemanticCandidate{}, harness.ErrPermissionDenied
	}
	return s.resolveCandidate(ctx, auth, auth.SessionID, auth.ProfileID, []Scope{scope}, id, 1, confirm)
}

func (s *Store) resolveCandidate(ctx context.Context, auth InputSnapshot, session, profile string, scopes []Scope, id string, version int64, confirm bool) (SemanticCandidate, error) {
	var result SemanticCandidate
	err := transact(ctx, s.db, func(tx *sql.Tx) error {
		if session == "" || profile == "" || id == "" {
			return harness.ErrNotFound
		}
		var m InputSnapshot
		var err error
		by := "operator"
		if auth.RunID != "" {
			m, err = semanticAuthority(ctx, tx, auth)
			if err != nil {
				return err
			}
			by = "chat"
		}
		if err = refreshSemanticCandidates(ctx, tx, session, profile); err != nil {
			return err
		}
		c, err := readCandidate(tx.QueryRowContext(ctx, "SELECT "+candidateColumns+" FROM memory_semantic_candidates WHERE id=? AND session_id=? AND profile_id=?", id, session, profile))
		if errors.Is(err, sql.ErrNoRows) {
			return harness.ErrNotFound
		}
		if err != nil {
			return err
		}
		scope, ok := allowedSemanticScope(scopes, c.scopeKey, c.Decision.Scope)
		if !ok {
			return harness.ErrNotFound
		}
		if by == "chat" && m.Scopes[scope.kind].Key != scope.key {
			return harness.ErrPermissionDenied
		}
		result = c.SemanticCandidate
		want := "cancelled"
		if confirm {
			want = "confirmed"
		}
		if c.Status != "pending" {
			if version != c.Version && version != c.Version-1 {
				return ErrVersionConflict
			}
			if c.Status == want || c.Status == "expired" || c.Status == "conflict" {
				return nil
			}
			return ErrVersionConflict
		}
		if version != c.Version {
			return ErrVersionConflict
		}
		origin, err := inputSnapshot(ctx, tx, c.RunID, c.InputID)
		if err != nil {
			return err
		}
		if !origin.Writable || origin.SessionID != session || origin.ProfileID != profile || origin.Scopes[scope.kind].Key != scope.key {
			return harness.ErrNotFound
		}
		if by == "chat" {
			if m.Sequence <= origin.Sequence {
				return rejectWrite("confirmation_requires_later_input")
			}
			state, err := semanticDisposition(ctx, tx, m)
			if err != nil {
				return err
			}
			if state != "" {
				return rejectWrite("input_decision_already_recorded")
			}
		}
		var receipt []byte
		if confirm {
			actor := origin
			if by == "chat" {
				actor = m
			}
			r, err := s.commitSemanticTx(ctx, tx, origin, actor, scope, c.Decision, c.sha, c.ID)
			if err != nil {
				return err
			}
			result.Receipt = &r
			receipt, err = json.Marshal(r)
			if err != nil {
				return err
			}
		}
		if by == "chat" {
			if err = markSemanticInput(ctx, tx, m, "resolved"); err != nil {
				return err
			}
		}
		if want == "confirmed" {
			_, err = tx.ExecContext(ctx, `UPDATE memory_semantic_candidates SET status='cancelled',version=version+1,decision=json_remove(CAST(decision AS TEXT),'$.content'),resolved_by=?,resolved_input_id=? WHERE input_id=? AND run_id=? AND status='pending' AND id<>?`, by, m.InputID, c.InputID, c.RunID, c.ID)
			if err != nil {
				return err
			}
		}
		res, err := tx.ExecContext(ctx, `UPDATE memory_semantic_candidates SET status=?,version=version+1,receipt=?,decision=json_remove(CAST(decision AS TEXT),'$.content'),resolved_by=?,resolved_input_id=? WHERE id=? AND status='pending' AND version=?`, want, receipt, by, m.InputID, c.ID, version)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrVersionConflict
		}
		result.Version++
		result.Status = want
		result.Decision.Content = ""
		return nil
	})
	if err != nil {
		return SemanticCandidate{}, err
	}
	return result, nil
}
