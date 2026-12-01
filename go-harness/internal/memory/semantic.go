package memory

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/secrets"
)

const SemanticNotePolicy = "personal-semantic-v1"

// Additive tables leave checkpoints and clients using earlier write policies readable.
const semanticSchema = `
CREATE TABLE IF NOT EXISTS memory_semantic_inputs(
 run_id TEXT NOT NULL,input_id TEXT NOT NULL,disposition TEXT NOT NULL,PRIMARY KEY(run_id,input_id));
CREATE TABLE IF NOT EXISTS memory_semantic_operations(
 operation_id TEXT PRIMARY KEY REFERENCES memory_operations(operation_id) ON DELETE CASCADE,
 session_id TEXT NOT NULL, profile_id TEXT NOT NULL, run_id TEXT NOT NULL, input_id TEXT NOT NULL,
 slot INTEGER NOT NULL, scope_key TEXT NOT NULL, source_kind TEXT NOT NULL, source_input_id TEXT NOT NULL,
 source_sha TEXT NOT NULL, candidate_id TEXT NOT NULL DEFAULT '', UNIQUE(run_id,input_id,slot));
CREATE TABLE IF NOT EXISTS memory_semantic_candidates(
 id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES harness_sessions(id) ON DELETE CASCADE,
 profile_id TEXT NOT NULL, run_id TEXT NOT NULL, input_id TEXT NOT NULL, scope_key TEXT NOT NULL,
 ordinal INTEGER NOT NULL, decision BLOB NOT NULL, source_sha TEXT NOT NULL, status TEXT NOT NULL, version INTEGER NOT NULL,
 expires_at INTEGER NOT NULL, receipt BLOB, resolved_input_id TEXT NOT NULL DEFAULT '', resolved_by TEXT NOT NULL DEFAULT '');
CREATE INDEX IF NOT EXISTS memory_semantic_pending ON memory_semantic_candidates(session_id,profile_id,status,expires_at);
`

// Only the host-authorized semantic route supplies decisions. Text is the
// canonical, user-intended note, independent of how they phrased their request.
type SemanticDecision struct {
	Action           string    `json:"action"`
	Scope            ScopeKind `json:"scope"`
	Category         string    `json:"category,omitempty"`
	Content          string    `json:"content,omitempty"`
	Verbatim         bool      `json:"verbatim,omitempty"`
	FactID           string    `json:"fact_id,omitempty"`
	ExpectedRevision int64     `json:"expected_revision"`
	SourceKind       string    `json:"source_kind"`
	SourceInputID    string    `json:"source_input_id,omitempty"`
	SourceRef        string    `json:"source_ref,omitempty"`
	Slot             int       `json:"slot,omitempty"`
}

type SemanticCandidate struct {
	ID        string           `json:"proposal_id"`
	Version   int64            `json:"version"`
	Status    string           `json:"status"`
	SessionID string           `json:"session_id"`
	ProfileID string           `json:"profile_id"`
	RunID     string           `json:"run_id"`
	InputID   string           `json:"input_id"`
	Decision  SemanticDecision `json:"decision"`
	ExpiresAt time.Time        `json:"expires_at"`
	Receipt   *Receipt         `json:"receipt,omitempty"`
}

func previousUserInput(ctx context.Context, q sourceQuery, current InputSnapshot) (InputSnapshot, error) {
	var runID, inputID string
	err := q.QueryRowContext(ctx, `SELECT e.run_id,r.input_id FROM harness_events e JOIN harness_runs r ON r.id=e.run_id AND r.session_id=e.session_id
 WHERE e.session_id=? AND e.sequence<? AND json_extract(CAST(e.event AS TEXT),'$.kind')='user_message'
 AND NOT EXISTS(SELECT 1 FROM harness_conversation_hidden_events h WHERE h.session_id=e.session_id AND e.sequence BETWEEN h.first_sequence AND h.last_sequence)
 ORDER BY e.sequence DESC LIMIT 1`, current.SessionID, current.Sequence).Scan(&runID, &inputID)
	if errors.Is(err, sql.ErrNoRows) {
		return InputSnapshot{}, harness.ErrNotFound
	}
	if err != nil {
		return InputSnapshot{}, err
	}
	return inputSnapshot(ctx, q, runID, inputID)
}

func (s *Store) PreviousUserMemoryInput(ctx context.Context, current InputSnapshot) (InputSnapshot, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return InputSnapshot{}, err
	}
	defer tx.Rollback()
	m, err := semanticAuthority(ctx, tx, current)
	if err != nil {
		return InputSnapshot{}, err
	}
	prior, err := previousUserInput(ctx, tx, m)
	if errors.Is(err, ErrSourceSnapshotMissing) || errors.Is(err, sql.ErrNoRows) {
		return InputSnapshot{}, harness.ErrNotFound
	}
	if err != nil {
		return InputSnapshot{}, err
	}
	if !prior.Writable || prior.ProfileID != m.ProfileID || prior.SessionID != m.SessionID || prior.Workspace != m.Workspace {
		return InputSnapshot{}, harness.ErrNotFound
	}
	return prior, nil
}

func checkSemanticVisibility(ctx context.Context, q sourceQuery, m InputSnapshot) error {
	var hidden bool
	err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM harness_conversation_hidden_events WHERE session_id=? AND ? BETWEEN first_sequence AND last_sequence)", m.SessionID, m.Sequence).Scan(&hidden)
	if err == nil && hidden {
		return ErrSourceSuperseded
	}
	return err
}

func semanticAuthority(ctx context.Context, q sourceQuery, handle InputSnapshot) (InputSnapshot, error) {
	m, err := inputSnapshot(ctx, q, handle.RunID, handle.InputID)
	if err != nil {
		return m, err
	}
	if !m.Writable || m.WritePolicy != WritePolicy || m.ProfileID == "" || m.SessionID != handle.SessionID || m.ProfileID != handle.ProfileID || strings.TrimSpace(m.Text) == "" {
		return m, harness.ErrPermissionDenied
	}
	return m, checkSemanticVisibility(ctx, q, m)
}

var semanticCredential = regexp.MustCompile(`(?i)(?:-----BEGIN [A-Z ]*PRIVATE KEY-----|(?:密码|口令|密钥|令牌|验证码|私钥|凭据)(?:是|为|[\s:=：])|\b(?:password|passphrase|api[ _-]?key|secret|(?:access[ _-]?)?token|authorization|private[ _-]?key)\s*(?:is\b|[:=])|\b(?:bearer|basic)\s+[A-Za-z0-9+/_=-]{6,}|\b(?:sk-(?:proj|ant)-|github_pat_|gh[pousr]_|xox[baprs]-)[A-Za-z0-9_-]{12,}|[a-z][a-z0-9+.-]*://[^\s/@]+:[^\s/@]+@)`)

func semanticSensitive(text string) bool {
	return credentialLike.MatchString(text) || semanticCredential.MatchString(text) || secrets.ContainsKnown(text) || strings.Contains(text, "{{secret:")
}

func normalizeSemantic(m InputSnapshot, scope Scope, d SemanticDecision) (SemanticDecision, error) {
	if d.Scope == "" {
		d.Scope = scope.kind
	}
	if scope.key == "" || d.Scope != scope.kind || m.Scopes[d.Scope].Key != scope.key || (d.Scope != GlobalScope && d.Scope != WorkspaceScope) {
		return d, harness.ErrPermissionDenied
	}
	if d.Slot < 0 || d.Slot >= 32 || len(d.FactID) > 256 || strings.ContainsRune(d.FactID, 0) || !utf8.ValidString(d.FactID) {
		return d, harness.ErrInvalidInput
	}
	if !d.Verbatim {
		d.Content = strings.TrimSpace(d.Content)
	}
	switch d.Action {
	case "create":
		if d.FactID != "" || d.ExpectedRevision != 0 {
			return d, harness.ErrInvalidInput
		}
		if d.Category == "" {
			if d.Scope == WorkspaceScope {
				d.Category = "project"
			} else {
				d.Category = "profile"
			}
		}
	case "update", "forget":
		if d.FactID == "" || d.ExpectedRevision < 1 {
			return d, rejectWrite("semantic_target_required")
		}
	default:
		return d, harness.ErrInvalidInput
	}
	if d.Category != "" && (d.Scope == GlobalScope && d.Category != "profile" && d.Category != "preference" || d.Scope == WorkspaceScope && d.Category != "project") {
		return d, rejectWrite("scope_category")
	}
	if d.Action == "forget" {
		if d.Content != "" || d.Verbatim {
			return d, harness.ErrInvalidInput
		}
	} else {
		if strings.TrimSpace(d.Content) == "" || !utf8.ValidString(d.Content) || strings.ContainsRune(d.Content, 0) || len(d.Content) > MaxExplicitNoteBytes {
			return d, rejectWrite("invalid_note_length")
		}
		if semanticSensitive(d.Content) {
			return d, rejectWrite("secret_value")
		}
	}
	if d.SourceKind == "" {
		d.SourceKind = "current_user"
	}
	if d.SourceRef != "" && d.SourceKind != "external" {
		return d, rejectWrite("semantic_source")
	}
	return d, nil
}

func semanticSource(ctx context.Context, tx *sql.Tx, auth InputSnapshot, scope Scope, d *SemanticDecision) (InputSnapshot, string, error) {
	m := auth
	text := auth.Text
	switch d.SourceKind {
	case "current_user":
	case "external":
		inputID, callID, err := parseDocumentRef(d.SourceRef)
		if err != nil {
			return m, "", err
		}
		var doc SemanticToolDocument
		m, doc, err = findSemanticDocument(ctx, tx, auth, inputID, callID)
		if err != nil {
			return m, "", err
		}
		if m.Scopes[scope.kind].Key != scope.key {
			return m, "", harness.ErrPermissionDenied
		}
		text = doc.Text
	case "previous_user", "previous_assistant":
		var err error
		m, err = previousUserInput(ctx, tx, auth)
		if err != nil {
			return m, "", err
		}
		if !m.Writable || m.ProfileID != auth.ProfileID || m.SessionID != auth.SessionID || m.Workspace != auth.Workspace || m.Scopes[scope.kind].Key != scope.key {
			return m, "", harness.ErrPermissionDenied
		}
		text = m.Text
		if d.SourceKind == "previous_assistant" {
			text, err = previousAssistantText(ctx, tx, auth)
			if err != nil {
				return m, "", err
			}
		}
	default:
		return m, "", rejectWrite("semantic_source")
	}
	if d.SourceInputID != "" && d.SourceInputID != m.InputID {
		return m, "", rejectWrite("semantic_source")
	}
	if d.Verbatim {
		original := text
		if d.SourceKind == "current_user" || d.SourceKind == "previous_user" {
			original = strings.TrimSuffix(original, "\n") // inputSnapshot's separator after the last content part
		}
		if !strings.Contains(original, d.Content) {
			return m, "", rejectWrite("verbatim_source")
		}
	}
	d.SourceInputID = m.InputID
	return m, fmt.Sprintf("%x", sha256.Sum256([]byte(text))), nil
}

// A pending decision cannot resurrect text after a deletion or target a newer
// fact discovered during a retry. Unrelated non-destructive writes do not conflict.
func checkSemanticTarget(ctx context.Context, tx *sql.Tx, m InputSnapshot, scope Scope, d SemanticDecision) error {
	pinned, ok := m.Scopes[scope.kind]
	if !ok || pinned.Key != scope.key {
		return harness.ErrPermissionDenied
	}
	var removed bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM memory_fact_revisions r JOIN memory_facts f ON f.id=r.fact_id WHERE f.scope_key=? AND r.deleted=1 AND r.scope_revision>?)`, scope.key, pinned.Revision).Scan(&removed)
	if err != nil {
		return err
	}
	epoch, err := deletionEpochTx(ctx, tx, scope.key)
	if err != nil {
		return err
	}
	if removed || epoch != pinned.DeleteEpoch {
		return ErrSourceSuperseded
	}
	if d.Action == "create" {
		return nil
	}
	var revision, changed int64
	var deleted bool
	var category string
	err = tx.QueryRowContext(ctx, `SELECT f.head_revision,f.deleted,r.scope_revision,r.category FROM memory_facts f JOIN memory_fact_revisions r ON r.fact_id=f.id AND r.revision=f.head_revision WHERE f.scope_key=? AND f.id=?`, scope.key, d.FactID).Scan(&revision, &deleted, &changed, &category)
	if errors.Is(err, sql.ErrNoRows) {
		return harness.ErrNotFound
	}
	if err != nil {
		return err
	}
	if deleted || revision != d.ExpectedRevision || changed > pinned.Revision {
		return ErrVersionConflict
	}
	if d.Category != "" && category != d.Category {
		return rejectWrite("target_category")
	}
	return nil
}

func semanticReceipt(ctx context.Context, tx *sql.Tx, m InputSnapshot, slot int) (Receipt, bool, error) {
	var r Receipt
	var raw []byte
	err := tx.QueryRowContext(ctx, `SELECT o.receipt FROM memory_semantic_operations s JOIN memory_operations o ON o.operation_id=s.operation_id WHERE s.session_id=? AND s.profile_id=? AND s.run_id=? AND s.input_id=? AND s.slot=?`, m.SessionID, m.ProfileID, m.RunID, m.InputID, slot).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return r, false, nil
	}
	if err != nil {
		return r, false, err
	}
	err = json.Unmarshal(raw, &r)
	return r, true, err
}

func markSemanticInput(ctx context.Context, tx *sql.Tx, m InputSnapshot, status string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO memory_semantic_inputs(run_id,input_id,disposition) VALUES(?,?,?) ON CONFLICT(run_id,input_id) DO NOTHING`, m.RunID, m.InputID, status)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE memory_inputs SET decision='explicit_action' WHERE run_id=? AND input_id=?`, m.RunID, m.InputID)
	return err
}

func semanticDisposition(ctx context.Context, tx *sql.Tx, m InputSnapshot) (string, error) {
	var status string
	err := tx.QueryRowContext(ctx, "SELECT disposition FROM memory_semantic_inputs WHERE run_id=? AND input_id=?", m.RunID, m.InputID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return status, err
}

func (s *Store) RecordSemanticNoChange(ctx context.Context, auth InputSnapshot) error {
	return transact(ctx, s.db, func(tx *sql.Tx) error {
		m, err := semanticAuthority(ctx, tx, auth)
		if err != nil {
			return err
		}
		return markSemanticInput(ctx, tx, m, "no_change")
	})
}

func (s *Store) SemanticInputDisposition(ctx context.Context, auth InputSnapshot) (string, error) {
	var status string
	err := transact(ctx, s.db, func(tx *sql.Tx) error {
		m, err := semanticAuthority(ctx, tx, auth)
		if err != nil {
			return err
		}
		status, err = semanticDisposition(ctx, tx, m)
		return err
	})
	return status, err
}

func (s *Store) SemanticInputReceipt(ctx context.Context, auth InputSnapshot) (Receipt, error) {
	var r Receipt
	err := transact(ctx, s.db, func(tx *sql.Tx) error {
		m, err := semanticAuthority(ctx, tx, auth)
		if err != nil {
			return err
		}
		var exists bool
		r, exists, err = semanticReceipt(ctx, tx, m, 0)
		if exists || err != nil {
			return err
		}
		var raw []byte
		err = tx.QueryRowContext(ctx, "SELECT receipt FROM memory_semantic_candidates WHERE session_id=? AND profile_id=? AND resolved_input_id=? AND resolved_by='chat' AND status='confirmed' LIMIT 1", m.SessionID, m.ProfileID, m.InputID).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return harness.ErrNotFound
		}
		if err != nil {
			return err
		}
		return json.Unmarshal(raw, &r)
	})
	return r, err
}

func (s *Store) ApplySemantic(ctx context.Context, auth InputSnapshot, scope Scope, d SemanticDecision) (Receipt, error) {
	var r Receipt
	err := transact(ctx, s.db, func(tx *sql.Tx) error {
		m, err := semanticAuthority(ctx, tx, auth)
		if err != nil {
			return err
		}
		d, err = normalizeSemantic(m, scope, d)
		if err != nil {
			return err
		}
		var exists bool
		r, exists, err = semanticReceipt(ctx, tx, m, d.Slot)
		if err != nil || exists {
			return err
		}
		if d.SourceKind == "external" {
			return rejectWrite("candidate_confirmation_required")
		}
		disposition, err := semanticDisposition(ctx, tx, m)
		if err != nil {
			return err
		}
		if disposition != "" && disposition != "applied" {
			return rejectWrite("input_decision_already_recorded")
		}
		src, sha, err := semanticSource(ctx, tx, m, scope, &d)
		if err != nil {
			return err
		}
		if err = checkSemanticTarget(ctx, tx, src, scope, d); err != nil {
			return err
		}
		r, err = s.commitSemanticTx(ctx, tx, m, m, scope, d, sha, "")
		return err
	})
	return r, err
}

func (s *Store) commitSemanticTx(ctx context.Context, tx *sql.Tx, origin, authorizing InputSnapshot, scope Scope, d SemanticDecision, sha, candidate string) (Receipt, error) {
	if err := checkSemanticTarget(ctx, tx, origin, scope, d); err != nil {
		return Receipt{}, err
	}
	op := OperationID(SemanticNotePolicy, origin.RunID, origin.InputID, fmt.Sprint(d.Slot))
	provenance, err := contextProvenance(ctx, tx, authorizing)
	if err != nil {
		return Receipt{}, err
	}
	if origin.ContextExternal || authorizing.ContextExternal || d.SourceKind == "external" || d.SourceKind == "previous_assistant" {
		provenance = ExternalContextProvenance
	}
	u := Mutation{semantic: true, SchemaVersion: 2, RequireSnapshot: true, OperationID: op, Content: d.Content, ExpectedRevision: d.ExpectedRevision,
		Source: Source{ID: op, Kind: "operator", ActorID: "single-user", RunID: authorizing.RunID, InputID: authorizing.InputID, EventSequence: authorizing.Sequence, PolicyVersion: SemanticNotePolicy, Provenance: provenance}}
	if candidate != "" && origin.InputID == authorizing.InputID {
		u.Source.ActorID = PersonalManagementActor
	}
	switch d.Action {
	case "create":
		u.Action, u.Category = "remember", d.Category
		h := sha256.Sum256([]byte(op))
		u.Key = fmt.Sprintf("%s.note.%x", d.Category, h[:12])
		if candidate == "" && d.SourceKind == "current_user" {
			key, revision, err := semanticRestoreSlot(ctx, tx, origin, scope, d, sha)
			if err != nil {
				return Receipt{}, err
			}
			if key != "" {
				u.Key, u.ExpectedRevision = key, revision
			}
		}
	case "update":
		u.Action, u.FactID = "edit", d.FactID
	case "forget":
		u.Action, u.FactID = "forget", d.FactID
	}
	r, err := s.mutateTx(ctx, tx, scope, u)
	if err != nil {
		return Receipt{}, err
	}
	if d.Action == "create" && u.ExpectedRevision > 0 {
		// A restored typed slot retains its verified value identity only if the
		// independently chosen canonical content is byte-for-byte identical.
		_, err = tx.ExecContext(ctx, `INSERT INTO memory_value_identities(fact_id,revision,policy,slot_key,value_sha,content_sha)
 SELECT fact_id,?,policy,slot_key,value_sha,content_sha FROM memory_value_identities
 WHERE fact_id=? AND revision=? AND slot_key=? AND policy=? AND content_sha=?`, r.Revision, r.FactID, u.ExpectedRevision-1, u.Key, RelearnPolicy, fmt.Sprintf("%x", sha256.Sum256([]byte(d.Content))))
		if err != nil {
			return Receipt{}, err
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO memory_semantic_operations(operation_id,session_id,profile_id,run_id,input_id,slot,scope_key,source_kind,source_input_id,source_sha,candidate_id) VALUES(?,?,?,?,?,?,?,?,?,?,?)`, op, origin.SessionID, origin.ProfileID, origin.RunID, origin.InputID, d.Slot, scope.key, d.SourceKind, d.SourceInputID, sha, candidate)
	if err == nil {
		err = markSemanticInput(ctx, tx, origin, "applied")
	}
	if err == nil && origin.InputID != authorizing.InputID {
		err = markSemanticInput(ctx, tx, authorizing, "resolved")
	}
	return r, err
}

// Look up an unambiguous deleted lineage without offering deleted text to the
// judge. Only a fresh, directly authorized create can reuse a slot. The caller
// has already checked deletion fences against this input's original snapshot.
func semanticRestoreSlot(ctx context.Context, tx *sql.Tx, m InputSnapshot, scope Scope, d SemanticDecision, sha string) (string, int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT s.slot_key,f.head_revision
 FROM memory_facts f JOIN memory_slots s ON s.scope_key=f.scope_key AND s.fact_id=f.id
 JOIN memory_fact_revisions p ON p.fact_id=f.id AND p.revision=f.head_revision-1 AND p.deleted=0
 LEFT JOIN memory_semantic_operations sem ON sem.operation_id=substr(p.source_id,11)
 LEFT JOIN memory_inputs old ON old.run_id=p.source_run_id AND old.input_id=p.source_input_id
 LEFT JOIN memory_explicit_evidence e ON e.operation_id=substr(p.source_id,11)
 WHERE f.scope_key=? AND f.deleted=1 AND p.category=? AND (
 p.content=? OR (p.policy_version=? AND sem.source_kind='current_user' AND sem.candidate_id='' AND sem.source_sha=?)
 OR (p.policy_version=? AND json_extract(CAST(old.manifest AS TEXT),'$.input_sha')=?)
 OR (p.policy_version=? AND e.source_kind='current' AND e.text_sha=?))
 LIMIT 2`, scope.key, d.Category, d.Content, SemanticNotePolicy, sha, ExplicitPolicyV2, m.InputSHA, ExplicitNotePolicy, sha)
	if err != nil {
		return "", 0, err
	}
	defer rows.Close()
	var key string
	var revision int64
	for rows.Next() {
		if key != "" {
			return "", 0, nil
		}
		if err = rows.Scan(&key, &revision); err != nil {
			return "", 0, err
		}
	}
	return key, revision, rows.Err()
}
