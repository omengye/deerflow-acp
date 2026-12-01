package memory

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

// Ref identifies both the originating input and the native call. A model's
// unqualified call ID is only a retrieval hint; a choice stores this exact ref.
type SemanticToolDocument struct {
	InputID string
	Ref     string
	Text    string
}

const maxSemanticDocumentBytes = 32 << 10

func documentRef(input, call string) string {
	return "tool." + base64.RawURLEncoding.EncodeToString([]byte(input)) + "." + base64.RawURLEncoding.EncodeToString([]byte(call))
}

func parseDocumentRef(ref string) (string, string, error) {
	if len(ref) > 1024 {
		return "", "", harness.ErrInvalidInput
	}
	parts := strings.Split(ref, ".")
	if len(parts) != 3 || parts[0] != "tool" {
		return "", "", rejectWrite("document_source_required")
	}
	input, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || len(input) == 0 || len(input) > 256 {
		return "", "", harness.ErrInvalidInput
	}
	call, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(call) == 0 || len(call) > 256 {
		return "", "", harness.ErrInvalidInput
	}
	if documentRef(string(input), string(call)) != ref {
		return "", "", harness.ErrInvalidInput
	}
	return string(input), string(call), nil
}

func (s *Store) SemanticToolSource(ctx context.Context, auth InputSnapshot, callID string) (SemanticToolDocument, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return SemanticToolDocument{}, err
	}
	defer tx.Rollback()
	m, err := semanticAuthority(ctx, tx, auth)
	if err != nil {
		return SemanticToolDocument{}, err
	}
	_, doc, err := findSemanticDocument(ctx, tx, m, "", callID)
	return doc, err
}

func findSemanticDocument(ctx context.Context, tx *sql.Tx, auth InputSnapshot, inputID, callID string) (InputSnapshot, SemanticToolDocument, error) {
	if len(callID) > 256 || strings.ContainsRune(callID, 0) || !utf8.ValidString(callID) {
		return InputSnapshot{}, SemanticToolDocument{}, harness.ErrInvalidInput
	}
	sources := []InputSnapshot{auth}
	if inputID != auth.InputID {
		prior, err := previousUserInput(ctx, tx, auth)
		switch {
		case err == nil:
			if prior.Writable && prior.ProfileID == auth.ProfileID && prior.SessionID == auth.SessionID && prior.Workspace == auth.Workspace {
				sources = append(sources, prior)
			}
		case errors.Is(err, harness.ErrNotFound), errors.Is(err, ErrSourceSnapshotMissing), errors.Is(err, sql.ErrNoRows):
		default:
			return InputSnapshot{}, SemanticToolDocument{}, err
		}
	}
	var chosen InputSnapshot
	var result SemanticToolDocument
	for _, m := range sources {
		if inputID != "" && m.InputID != inputID {
			continue
		}
		doc, err := semanticDocumentInRun(ctx, tx, auth, m, callID)
		if err == nil && result.Ref != "" {
			err = errMultipleDocumentSources
		}
		if errors.Is(err, errMultipleDocumentSources) {
			if callID == "" {
				return InputSnapshot{}, SemanticToolDocument{}, harness.ErrNotFound
			}
			return InputSnapshot{}, SemanticToolDocument{}, rejectWrite("ambiguous_document_source")
		}
		if errors.Is(err, harness.ErrNotFound) {
			continue
		}
		if err != nil {
			return InputSnapshot{}, SemanticToolDocument{}, err
		}
		chosen, result = m, doc
	}
	if result.Ref == "" {
		return InputSnapshot{}, SemanticToolDocument{}, harness.ErrNotFound
	}
	return chosen, result, nil
}

var errMultipleDocumentSources = errors.New("multiple eligible document sources")

func semanticDocumentInRun(ctx context.Context, tx *sql.Tx, auth, m InputSnapshot, callID string) (SemanticToolDocument, error) {
	rows, err := tx.QueryContext(ctx, `SELECT t.tool_call_id,t.receipt FROM harness_tool_receipts t JOIN harness_runs r ON r.id=t.run_id AND r.session_id=t.session_id
 WHERE t.session_id=? AND t.run_id=? AND (?='' OR t.tool_call_id=?) AND t.state='completed' AND length(t.receipt)<=131072
 AND (r.id=? OR (r.status='completed' AND r.stop_reason='end_turn'))
 AND json_extract(CAST(t.receipt AS TEXT),'$.toolName') IN('read_file','web_fetch')
 AND EXISTS(SELECT 1 FROM harness_events e WHERE e.session_id=t.session_id AND e.run_id=t.run_id AND e.sequence>? AND (e.run_id=? OR e.sequence<?)
 AND json_extract(CAST(e.event AS TEXT),'$.kind')='tool_end' AND json_extract(CAST(e.event AS TEXT),'$.status')='completed'
 AND COALESCE(json_extract(CAST(e.event AS TEXT),'$.agentName'),'') IN('','deerflow')
 AND json_extract(CAST(e.event AS TEXT),'$.toolCallId')=t.tool_call_id AND json_extract(CAST(e.event AS TEXT),'$.toolName')=json_extract(CAST(t.receipt AS TEXT),'$.toolName')
 AND json_extract(CAST(e.event AS TEXT),'$.receipt.version')=t.version
 AND json_extract(CAST(e.event AS TEXT),'$.receipt.result')=json_extract(CAST(t.receipt AS TEXT),'$.result')
 AND NOT EXISTS(SELECT 1 FROM harness_conversation_hidden_events h WHERE h.session_id=e.session_id AND e.sequence BETWEEN h.first_sequence AND h.last_sequence))`,
		auth.SessionID, m.RunID, callID, callID, auth.RunID, m.Sequence, auth.RunID, auth.Sequence)
	if err != nil {
		return SemanticToolDocument{}, err
	}
	defer rows.Close()
	var result SemanticToolDocument
	for rows.Next() {
		var id string
		var raw []byte
		if err = rows.Scan(&id, &raw); err != nil {
			return SemanticToolDocument{}, err
		}
		var receipt harness.ToolReceipt
		if err = json.Unmarshal(raw, &receipt); err != nil {
			return SemanticToolDocument{}, err
		}
		if receipt.SessionID != m.SessionID || receipt.RunID != m.RunID || receipt.ToolCallID != id || len(id) == 0 || len(id) > 256 || !utf8.ValidString(id) || strings.ContainsRune(id, 0) || receipt.State != harness.ReceiptCompleted || receipt.Review != nil || receipt.ResultTruncated || receipt.Error != "" {
			continue
		}
		body, err := semanticDocumentBody(receipt)
		if err != nil {
			if callID == "" {
				continue
			}
			return SemanticToolDocument{}, err
		}
		if result.Ref != "" {
			return SemanticToolDocument{}, errMultipleDocumentSources
		}
		result = SemanticToolDocument{InputID: m.InputID, Ref: documentRef(m.InputID, id), Text: body}
	}
	if err = rows.Err(); err != nil {
		return SemanticToolDocument{}, err
	}
	if result.Ref == "" {
		return SemanticToolDocument{}, harness.ErrNotFound
	}
	return result, nil
}

func semanticDocumentBody(receipt harness.ToolReceipt) (string, error) {
	if len(receipt.Result) != 1 {
		return "", harness.ErrNotFound
	}
	part := receipt.Result[0]
	mime := strings.ToLower(part.MimeType)
	if part.Type != "text" || part.Data != "" || part.Asset != nil || part.URI != "" || len(part.Text) > 64<<10 ||
		mime != "" && !strings.HasPrefix(mime, "text/") && mime != "application/json" {
		return "", harness.ErrNotFound
	}
	body := part.Text
	switch receipt.ToolName {
	case "read_file":
		// The file version is a hash in the tool's envelope, never document text.
		var envelope struct {
			Version   string
			Content   *string
			Truncated bool
		}
		if json.Unmarshal([]byte(body), &envelope) != nil || envelope.Version == "" || envelope.Content == nil || envelope.Truncated {
			return "", harness.ErrNotFound
		}
		body = *envelope.Content
	case "web_fetch":
		header, article, ok := strings.Cut(body, "\n\n")
		if !ok || !strings.HasPrefix(header, "Source: ") || strings.HasSuffix(article, "\n\n[truncated]") {
			return "", harness.ErrNotFound
		}
		body = article
	default:
		return "", harness.ErrNotFound
	}
	if strings.TrimSpace(body) == "" || len(body) > maxSemanticDocumentBytes || !utf8.ValidString(body) || strings.IndexFunc(body, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t' }) >= 0 {
		return "", harness.ErrNotFound
	}
	if semanticSensitive(body) {
		return "", rejectWrite("secret_value")
	}
	return body, nil
}
