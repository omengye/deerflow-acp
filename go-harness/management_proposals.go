package deerflow

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/localhost"
	"github.com/omengye/deerflow-acp/go-harness/internal/skillmaintenance"
	"github.com/omengye/deerflow-acp/go-harness/internal/skills"
)

func proposalManagementError(err error) error {
	if err == nil {
		return nil
	}
	var known *localhost.ManagementError
	if errors.As(err, &known) {
		return err
	}
	code, message := "operation_failed", "skill management operation failed"
	var publicationConflict *skills.PublicationConflict
	switch {
	case errors.As(err, &publicationConflict):
		code, message = publicationConflict.Code, publicationConflict.Error()
	case errors.Is(err, harness.ErrReconciliationRequired):
		code, message = "publication_reconciliation_required", "Approved publication has not completed; inspect its durable result before retrying."
	case errors.Is(err, harness.ErrSkillConflict), errors.Is(err, skills.ErrPublicationConflict), errors.Is(err, skillmaintenance.ErrConflict):
		code, message = "conflict", "Skill state changed; refresh the current record before retrying."
	case errors.Is(err, harness.ErrSkillValidation):
		code, message = "validation_failed", "Candidate checks are incomplete or failed."
	case errors.Is(err, harness.ErrInvalidInput):
		code, message = "invalid_request", "Invalid skill management request."
	case errors.Is(err, skillmaintenance.ErrInvalid):
		code, message = "invalid_request", "Invalid skill maintenance request."
	case errors.Is(err, skillmaintenance.ErrCapacity):
		code, message = "resource_limit", "Skill maintenance is waiting for storage or queue capacity."
	case errors.Is(err, harness.ErrSkillFeedbackLimit):
		code, message = "resource_limit", "Skill feedback revision limit reached."
	case errors.Is(err, harness.ErrSkillMissingReportLimit):
		code, message = "resource_limit", "Missing skill report revision limit reached."
	case errors.Is(err, harness.ErrPermissionDenied):
		code, message = "permission_denied", "The skill source is not currently authorized."
	case errors.Is(err, harness.ErrNotFound):
		code, message = "not_found", "The requested skill record was not found."
	}
	return &localhost.ManagementError{Code: code, Message: message}
}

func proposalFields(request localhost.ManagementRequest, allowed ...string) error {
	for key := range request.Fields {
		if key != "operation" && !slices.Contains(allowed, key) {
			return managementInvalid("unexpected skill management field: " + key)
		}
	}
	return nil
}

func optionalProposalString(fields map[string]json.RawMessage, key string, maximum int) (string, error) {
	raw, exists := fields[key]
	if !exists || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return "", nil
	}
	var value string
	if json.Unmarshal(raw, &value) != nil || len(value) > maximum || !utf8.ValidString(value) || strings.ContainsRune(value, 0) {
		return "", managementInvalid("invalid " + key)
	}
	return strings.TrimSpace(value), nil
}

func optionalProposalInteger(fields map[string]json.RawMessage, key string, fallback int64) (int64, error) {
	raw, exists := fields[key]
	if !exists {
		return fallback, nil
	}
	var value int64
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &value) != nil || value < 1 {
		return 0, managementInvalid("invalid " + key)
	}
	return value, nil
}

func managementProposalQuery(fields map[string]json.RawMessage) (harness.SkillQuery, error) {
	var q harness.SkillQuery
	var err error
	for key, out := range map[string]*string{"source_id": &q.SourceID, "name": &q.Name, "status": &q.Status, "cursor": &q.Cursor} {
		max := 128
		if key == "cursor" {
			max = 2048
		}
		if *out, err = optionalProposalString(fields, key, max); err != nil {
			return q, err
		}
	}
	limit, err := optionalProposalInteger(fields, "limit", 50)
	if err != nil {
		return q, err
	}
	if limit > 100 {
		return q, managementInvalid("limit must be 1..100")
	}
	q.Limit = int(limit)
	return q, nil
}
