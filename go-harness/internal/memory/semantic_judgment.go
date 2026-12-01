package memory

import (
	"bytes"
	"encoding/json"
	"errors"
	"unicode/utf8"
)

// SemanticJudgment is a proposed interpretation. It carries no write authority.
// A mutation still binds its selected IDs to the accepted input and host state.
type SemanticJudgment struct {
	Action      string             `json:"action"`
	Scope       string             `json:"scope,omitempty"`
	Category    string             `json:"category,omitempty"`
	Content     string             `json:"content,omitempty"`
	FactID      string             `json:"fact_id,omitempty"`
	CandidateID string             `json:"candidate_id,omitempty"`
	SourceKind  string             `json:"source_kind,omitempty"`
	SourceID    string             `json:"source_id,omitempty"`
	Mode        string             `json:"mode,omitempty"`
	Question    string             `json:"question,omitempty"`
	Choices     []string           `json:"choices,omitempty"`
	Options     []SemanticJudgment `json:"options,omitempty"`
}

var errSemanticJSON = errors.New("invalid memory intent response")

func DecodeSemanticJudgment(raw []byte) (SemanticJudgment, error) {
	var fields map[string]json.RawMessage
	if len(raw) > 64<<10 || !utf8.Valid(raw) || strictJSON(raw, &fields) != nil {
		return SemanticJudgment{}, errSemanticJSON
	}
	return decodeSemanticFields(fields, true)
}

func decodeSemanticFields(fields map[string]json.RawMessage, top bool) (SemanticJudgment, error) {
	var v SemanticJudgment
	stringsByName := map[string]*string{
		"action": &v.Action, "scope": &v.Scope, "category": &v.Category,
		"content": &v.Content, "fact_id": &v.FactID, "candidate_id": &v.CandidateID,
		"source_kind": &v.SourceKind, "source_id": &v.SourceID, "mode": &v.Mode, "question": &v.Question,
	}
	for key, field := range fields {
		if bytes.Equal(bytes.TrimSpace(field), []byte("null")) {
			return v, errSemanticJSON
		}
		switch {
		case stringsByName[key] != nil:
			if json.Unmarshal(field, stringsByName[key]) != nil {
				return v, errSemanticJSON
			}
		case key == "choices" && top:
			if json.Unmarshal(field, &v.Choices) != nil || len(v.Choices) > 4 {
				return v, errSemanticJSON
			}
		case key == "options" && top:
			var options []map[string]json.RawMessage
			if json.Unmarshal(field, &options) != nil || len(options) > 4 {
				return v, errSemanticJSON
			}
			for _, option := range options {
				parsed, err := decodeSemanticFields(option, false)
				if err != nil {
					return v, err
				}
				v.Options = append(v.Options, parsed)
			}
		default:
			return v, errSemanticJSON
		}
	}
	if v.Action == "" {
		return v, errSemanticJSON
	}
	return v, nil
}
