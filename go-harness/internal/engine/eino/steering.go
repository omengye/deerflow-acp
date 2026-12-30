package eino

import (
	"context"
	"fmt"
	"strconv"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
)

var errSteered = interaction.ErrSteered

const (
	steeringCursorKey       = "deerflow_steering_cursor_v1"
	steeringSequenceKey     = "deerflow_steering_sequence_v1"
	taskSteeringCursorKey   = "deerflow_task_steering_cursor_v1"
	taskSteeringSequenceKey = "deerflow_task_steering_sequence_v1"
)

func activeSteeringFeed(ctx context.Context) (interaction.SteeringFeed, string, string, bool, error) {
	if feed, ok := interaction.TaskSteering(ctx); ok {
		return feed, taskSteeringCursorKey, taskSteeringSequenceKey, true, nil
	}
	feed, ok := interaction.Steering(ctx)
	if !ok || IsDelegatedToolContext(ctx) {
		return interaction.SteeringFeed{}, "", "", false, nil
	}
	if _, active, err := CurrentRole(ctx); err != nil || active {
		return interaction.SteeringFeed{}, "", "", false, err
	}
	return feed, steeringCursorKey, steeringSequenceKey, true, nil
}

// A synchronous task inherits the worker context for dispatch fencing. Only
// the worker's own model may consume and acknowledge its steering messages.
func modelSteeringFeed(ctx context.Context) (interaction.SteeringFeed, string, string, bool, error) {
	if _, delegated := ctx.Value(roleInvocationKey{}).(string); delegated {
		return interaction.SteeringFeed{}, "", "", false, nil
	}
	return activeSteeringFeed(ctx)
}

func fenceDispatch(ctx context.Context) (context.Context, error) {
	feed, _, _, ok, err := activeSteeringFeed(ctx)
	if err != nil || !ok || feed.Pending == nil {
		return ctx, err
	}
	pending, err := feed.Pending(ctx)
	if err != nil {
		return ctx, err
	}
	if pending {
		return ctx, errSteered
	}
	return interaction.WithSteeringFence(ctx), nil
}

func (e *Engine) SteeringSupported() bool { return e.DurableExecutions() }

type steeringHistory struct {
	adk.BaseChatModelAgentMiddleware
}

func (*steeringHistory) BeforeModelRewriteState(ctx context.Context, state *adk.ChatModelAgentState, _ *adk.ModelContext) (context.Context, *adk.ChatModelAgentState, error) {
	feed, cursorKey, seqKey, ok, err := modelSteeringFeed(ctx)
	if err != nil || !ok || feed.Read == nil {
		return ctx, state, err
	}
	value, exists, err := adk.GetRunLocalValue(ctx, cursorKey)
	if err != nil {
		return ctx, state, err
	}
	var cursor int64
	if exists {
		var valid bool
		cursor, valid = value.(int64)
		if !valid || cursor < 0 {
			return ctx, state, harness.ErrExecutionConflict
		}
	}
	items, err := feed.Read(ctx, cursor)
	if err != nil {
		return ctx, state, err
	}
	if len(items) == 0 {
		return ctx, state, nil
	}
	copy := *state
	copy.Messages = append([]*schema.Message(nil), state.Messages...)
	for _, item := range items {
		if item.Sequence <= cursor || (item.Status != "accepted" && item.Status != "applied") {
			return ctx, state, harness.ErrExecutionConflict
		}
		message := schema.UserMessage(item.Text)
		message.Extra = map[string]any{seqKey: strconv.FormatInt(item.Sequence, 10)}
		copy.Messages = append(copy.Messages, message)
		cursor = item.Sequence
	}
	// Messages and cursor are serialized in the same native agent checkpoint.
	// On recovery an older cursor rehydrates any instruction missing from that
	// checkpoint; on a normal retry the instruction is never appended twice.
	if err = adk.SetRunLocalValue(ctx, cursorKey, cursor); err != nil {
		return ctx, state, err
	}
	return ctx, &copy, nil
}

func (m *trackedModel) applySteering(ctx context.Context, input []*schema.Message) error {
	feed, _, seqKey, ok, err := modelSteeringFeed(ctx)
	if err != nil || !ok || feed.Applied == nil {
		return err
	}
	if seqKey == taskSteeringSequenceKey {
		// Apply task steering only on the role's primary model calls, never on
		// auxiliary summary/compaction calls.
		if m.purpose != "" {
			return nil
		}
	} else if !m.nativeEndpoint || m.role || IsDelegatedToolContext(ctx) {
		return nil
	}
	var sequences []int64
	for _, message := range input {
		if message == nil || message.Role != schema.User {
			continue
		}
		if raw, ok := message.Extra[seqKey]; ok {
			text, valid := raw.(string)
			sequence, err := strconv.ParseInt(text, 10, 64)
			if !valid || err != nil || sequence < 1 {
				return fmt.Errorf("%w: invalid steering identity", harness.ErrExecutionConflict)
			}
			sequences = append(sequences, sequence)
		}
	}
	if len(sequences) == 0 {
		return nil
	}
	return feed.Applied(ctx, sequences)
}
