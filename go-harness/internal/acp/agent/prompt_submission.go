package agent

import (
	"context"
	"encoding/json"
	"time"
	"unicode/utf8"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/acp/protocol"
	hr "github.com/omengye/deerflow-acp/go-harness/internal/runtime"
)

const (
	lookupPromptMethod   = "_deerflow/lookup_prompt"
	promptInsertedMethod = "_deerflow/prompt_inserted"
)

type wireSubmission struct {
	RequestID string  `json:"requestId"`
	Key       *string `json:"idempotencyKey"`
}

func validSubmissionKey(key string) bool {
	return key != "" && utf8.ValidString(key) && utf8.RuneCountInString(key) <= 255
}

func (a *Agent) lookupPrompt(ctx context.Context, raw json.RawMessage) (any, error) {
	var req struct {
		SessionID string `json:"sessionId"`
		Key       string `json:"idempotencyKey"`
	}
	if err := decode(raw, &req); err != nil {
		return nil, err
	}
	if !validID(req.SessionID, 256) || !validSubmissionKey(req.Key) {
		return nil, rpcError(protocol.InvalidParams, "invalid prompt lookup")
	}
	runID, err := a.service.PromptRun(ctx, a.owner, req.SessionID, req.Key)
	if err != nil {
		return nil, err
	}
	if runID == "" {
		return map[string]string{}, nil
	}
	return map[string]string{"messageId": contentMessageID(harness.RunEvent{RunID: runID}, "user")}, nil
}

func (a *Agent) runPrompt(ctx context.Context, req promptRequest) (any, error) {
	var submission *hr.PromptSubmission
	var recordedID *string
	if req.Submission != nil {
		submission = a.v2PromptSubmission(req)
	} else if req.MessageID != "" && !a.v2Bridge.Load() {
		// A cancellation before commit can still produce a normal prompt reply.
		// Acknowledge only the ID of an event that was actually committed.
		submission = &hr.PromptSubmission{
			UserMessageID: req.MessageID,
			Inserted: func(context.Context, string, bool, int64) error {
				recordedID = &req.MessageID
				return nil
			},
		}
	}
	response, err := a.runResponse(func(emit harness.EventHandler) (harness.RunResult, error) {
		return a.service.RunSubmitted(hr.WithTransportCancellation(ctx), a.owner, req.SessionID, req.Prompt, emit, a.permission, submission)
	})
	if err != nil {
		return nil, err
	}
	response.UserMessageId = recordedID
	return response, nil
}

func (a *Agent) v2PromptSubmission(req promptRequest) *hr.PromptSubmission {
	submission := &hr.PromptSubmission{Inserted: func(ctx context.Context, runID string, duplicate bool, sequence int64) error {
		// Insertion wins a race with cancellation once SQLite commits. Keep the
		// acknowledgement alive on that connection even if the turn was stopped.
		wire, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		return a.connectionError(wire, a.peer.Notify(wire, promptInsertedMethod, map[string]any{
			"sessionId": req.SessionID, "requestId": req.Submission.RequestID,
			"messageId": contentMessageID(harness.RunEvent{RunID: runID}, "user"), "duplicate": duplicate, "sequence": sequence,
		}))
	}}
	if req.Submission.Key != nil {
		submission.Key = *req.Submission.Key
	}
	return submission
}
