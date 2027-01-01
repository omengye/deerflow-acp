package eino

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"google.golang.org/genai"
)

type reviewParseFailure string

func (e reviewParseFailure) Error() string { return string(e) }

func invalidReviewResponse(stage, detail, content string, retry bool) *harness.SkillValidationFailure {
	return &harness.SkillValidationFailure{Code: "review_response_invalid", Stage: stage, Retryable: retry, DetailCode: detail, ResponseDigest: fmt.Sprintf("%x", sha256.Sum256([]byte(content))), ResponseBytes: len(content)}
}

// provider.Text rejects tool calls and missing terminal frames at the ADK
// boundary. Only complete text reaches the private review parser.
func validateReviewResponse(text, finish string, report harness.SkillValidationReport, stage string) (skillDecision, error) {
	if text == "" && finish == "" {
		return skillDecision{}, invalidReviewResponse(stage, "empty_response", "", true)
	}
	if len(text) > 32<<10 {
		return skillDecision{}, invalidReviewResponse(stage, "response_too_large", text, false)
	}
	if finish != string(genai.FinishReasonStop) && finish != "stop" && finish != "end_turn" {
		failure := invalidReviewResponse(stage, "unexpected_finish_reason", text, false)
		failure.Code = "review_response_incomplete"
		switch finish {
		case string(genai.FinishReasonSafety), "content_filter", "refusal":
			failure.Code, failure.DetailCode = "review_refused", "provider_refusal"
		case string(genai.FinishReasonMaxTokens), "length", "max_tokens":
			failure.DetailCode = "output_truncated"
		}
		return skillDecision{}, failure
	}
	content := strings.TrimSpace(text)
	// Accept exactly one enclosing fence, not prose plus an extracted fragment.
	if strings.HasPrefix(content, "```json\n") || strings.HasPrefix(content, "```\n") || strings.HasPrefix(content, "```json\r\n") {
		_, tail, _ := strings.Cut(content, "\n")
		if strings.HasSuffix(tail, "\n```") {
			content = strings.TrimSpace(strings.TrimSuffix(tail, "\n```"))
		}
	}
	decision, err := parseSkillDecision(content)
	if err != nil {
		detail := "invalid_json"
		var classified reviewParseFailure
		if errors.As(err, &classified) {
			detail = string(classified)
		}
		return decision, invalidReviewResponse(stage, detail, text, detail != "duplicate_field")
	}
	if decision.BaseVersion != report.BaseVersion || decision.CandidateVersion != report.CandidateVersion {
		return decision, invalidReviewResponse(stage, "version_mismatch", text, false)
	}
	return decision, nil
}
