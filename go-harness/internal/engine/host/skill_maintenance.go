package host

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/provider"
	"github.com/omengye/deerflow-acp/go-harness/internal/skillmaintenance"
)

// Keep host admission causes machine-readable without echoing provider or
// database diagnostics (which may contain credentials or private input).
func skillMaintenanceFailure(err error) error {
	if errors.Is(err, skillmaintenance.ErrMatchInventoryChanged) {
		return errors.Join(harness.ErrSkillValidation, skillmaintenance.ErrMatchInventoryChanged, harness.ErrSkillConflict)
	}
	for _, cause := range []error{skillmaintenance.ErrCapacity, skillmaintenance.ErrConflict, skillmaintenance.ErrClock, skillmaintenance.ErrInvalid, harness.ErrSkillConflict, skillmaintenance.ErrSourceActive, harness.ErrPermissionDenied} {
		if errors.Is(err, cause) {
			return fmt.Errorf("%w: %w", harness.ErrSkillValidation, cause)
		}
	}
	return skillReviewError("maintenance model request or accounting failed")
}

func validSkillUsage(u *harness.Usage) bool {
	// These stages always send nonempty input and expect nonempty structured
	// output. A zero field may mean that the provider omitted that counter.
	return u != nil && u.InputTokens > 0 && u.OutputTokens > 0 && u.InputTokens <= 1<<40 && u.OutputTokens <= 1<<40 &&
		(u.TotalTokens == 0 || u.TotalTokens == u.InputTokens+u.OutputTokens)
}

func generateSkillText(ctx context.Context, broker skillmaintenance.Broker, chat *provider.Text, route harness.ModelRoute, stage, instruction, input string, output int) (provider.TextResult, error) {
	return generateSkillRequest(ctx, broker, chat, route, stage, provider.TextRequest{System: instruction, User: input, MaxOutputTokens: output})
}

func generateSkillRequest(ctx context.Context, broker skillmaintenance.Broker, chat *provider.Text, route harness.ModelRoute, stage string, req provider.TextRequest) (provider.TextResult, error) {
	var answer provider.TextResult
	payload, err := req.AccountingInput()
	if err != nil {
		return answer, skillReviewError("maintenance input cannot be encoded")
	}
	err = accountSkillCall(ctx, broker, route, stage, payload, req.MaxOutputTokens, func() (*harness.Usage, error) {
		var callErr error
		answer, callErr = chat.Generate(ctx, req)
		return answer.Usage, callErr
	})
	return answer, err
}

// All isolated maintenance model stages use this one accounting boundary.
// Reservations survive crashes. Failed or missing usage retains the full cap.
func accountSkillCall(ctx context.Context, broker skillmaintenance.Broker, route harness.ModelRoute, stage string, payload []byte, output int, generate func() (*harness.Usage, error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	identity, _ := json.Marshal([]any{route.Provider, route.Model, route.BaseURL, route.OutputTokenParameter, output})
	identity = appendModelAPIIdentity(identity, route.API)
	reservation, err := broker.Reserve(ctx, skillmaintenance.ModelCall{Stage: stage, ModelIdentity: fmt.Sprintf("%x", sha256.Sum256(identity)), InputDigest: fmt.Sprintf("%x", sha256.Sum256(payload)), InputTokens: int64(len(payload)) + 128, MaxOutputTokens: int64(output)})
	if err != nil {
		return err
	}
	u, callErr := generate()
	usage := skillmaintenance.Usage{}
	if callErr == nil && ctx.Err() == nil && validSkillUsage(u) {
		usage = skillmaintenance.Usage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens, Known: true}
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if err := broker.Settle(cleanup, reservation, usage); err != nil {
		return err
	}
	if callErr != nil || ctx.Err() != nil {
		if stage == "security" || stage == "quality" {
			if callErr == nil {
				callErr = ctx.Err()
			}
			return skillReviewRequestFailure(stage, callErr)
		}
		return skillReviewError("maintenance model request failed or timed out")
	}
	return nil
}
