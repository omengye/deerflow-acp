package provider

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

// MeteredText runs one isolated auxiliary request inside an existing host
// attempt. The caller's context supplies the logical owner of the operation.
// Auxiliary usage never replaces the conversation's context-window snapshot.
type MeteredText struct {
	Text           *Text
	Ledger         *budget.Ledger
	Scope          budget.Scope
	Emit           harness.EventHandler
	Model, Purpose string
}

func (m MeteredText) Generate(ctx context.Context, in TextRequest) (TextResult, error) {
	if err := ctx.Err(); err != nil {
		return TextResult{}, err
	}
	if m.Ledger == nil || m.Text == nil || in.MaxOutputTokens <= 0 {
		return TextResult{}, budget.ErrScope
	}
	payload, err := in.AccountingInput()
	if err != nil {
		return TextResult{}, err
	}
	schema, err := json.Marshal(in.JSONSchema)
	if err != nil {
		return TextResult{}, err
	}
	estimate := budget.EstimatedTextTokens(payload) + budget.EstimatedTextTokens(schema) + 16
	hash := sha256.New()
	hash.Write(payload)
	hash.Write(schema)
	fmt.Fprintf(hash, "/%d/%d", estimate, in.MaxOutputTokens)
	grant, err := m.Ledger.ReserveModel(ctx, m.Scope, budget.ModelRequest{
		OperationID: rand.Text(), Digest: fmt.Sprintf("%x", hash.Sum(nil)),
		InputTokens: estimate, MaxOutputTokens: in.MaxOutputTokens,
	})
	if err != nil {
		return TextResult{}, err
	}
	first, err := m.Ledger.MarkDispatched(ctx, grant)
	if err != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		_, settleErr := m.Ledger.Settle(cleanup, grant, budget.Settlement{Complete: true})
		return TextResult{}, errors.Join(err, settleErr)
	}
	if !first {
		return TextResult{}, budget.ErrConflict
	}
	if grant.MaxOutputTokens > 0 {
		in.MaxOutputTokens = grant.MaxOutputTokens
	}
	obs := Observation{started: time.Now(), attempt: 1}
	answer, callErr := m.Text.generate(ctx, in, &obs)
	if callErr == nil {
		callErr = ctx.Err()
	}
	// A dispatched request with a missing usage tail or a transport failure
	// keeps the conservative charge. Cancellation must not abort settlement.
	s := budget.Settlement{Usage: harness.Usage{InputTokens: grant.InputTokens, Estimated: true}}
	if u := answer.Usage; u != nil && callErr == nil && u.InputTokens > 0 && u.OutputTokens > 0 && u.TotalTokens == u.InputTokens+u.OutputTokens {
		s.Usage, s.Complete = *u, true
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	usage, err := m.Ledger.Settle(cleanup, grant, s)
	if err != nil {
		return answer, errors.Join(callErr, err)
	}
	if m.Emit != nil {
		resp := &model.LLMResponse{FinishReason: answer.Finish, Content: &genai.Content{}}
		events := obs.Finish(&Metrics{Model: m.Model}, grant, usage, resp, callErr)
		events = append(events, harness.RunEvent{Kind: "usage", Usage: &usage})
		for _, event := range events {
			event.SessionID, event.RunID = m.Scope.SessionID, m.Scope.MemberID
			if event.Timing != nil {
				event.Timing.Purpose = m.Purpose
			}
			if e := m.Emit(cleanup, event); e != nil {
				return answer, errors.Join(callErr, &budget.PersistenceError{Operation: "emit auxiliary usage", Err: e})
			}
		}
	}
	return answer, callErr
}
