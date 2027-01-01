package guard

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

func steeringFeed(ctx context.Context) (interaction.SteeringFeed, bool, bool) {
	if feed, ok := interaction.TaskSteering(ctx); ok {
		return feed, true, true
	}
	feed, ok := interaction.Steering(ctx)
	return feed, false, ok
}

func noSteering() error { return nil }

// readSteering runs under modelMu. The native event owns both the exact text
// and its sequence. If a prior attempt exited before acknowledging the host
// feed, its event is already in ADK history and must not be appended twice.
func (g *Guard) readSteering(ctx agent.Context, req *model.LLMRequest) (func() error, error) {
	feed, task, ok := steeringFeed(ctx)
	if !ok || feed.Read == nil {
		return noSteering, nil
	}
	items, err := feed.Read(ctx, g.cursor)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return noSteering, nil
	}
	if g.cfg.Sessions == nil || g.native == nil || g.native.ID() != g.cfg.NativeSessionID || g.native.AppName() != g.cfg.AppName || g.native.UserID() != g.cfg.UserID {
		return nil, harness.ErrExecutionConflict
	}
	key := "deerflow_steering_" + digest([]byte(g.cfg.RunID))
	if task {
		key = "deerflow_task_steering_" + digest([]byte(g.cfg.RunID))
	}
	if g.steeringKey != "" && g.steeringKey != key {
		return nil, harness.ErrExecutionConflict
	}
	g.steeringKey = key
	seen := map[int64]string{}
	if g.cursor == 0 {
		for ev := range g.native.Events().All() {
			val, exists := ev.Actions.StateDelta[key]
			if !exists {
				continue
			}
			raw, _ := val.(string)
			seq, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || seq < 1 || seen[seq] != "" || ev.Author != "user" || ev.Content == nil || len(ev.Content.Parts) != 1 || ev.Content.Parts[0] == nil || ev.Content.Parts[0].Text == "" {
				return nil, harness.ErrExecutionConflict
			}
			seen[seq] = ev.Content.Parts[0].Text
		}
	}
	cursor := g.cursor
	for _, item := range items {
		if item.Sequence <= cursor || strings.TrimSpace(item.Text) == "" || (item.Status != "accepted" && item.Status != "applied") || (!task && (item.SessionID != g.cfg.SessionID || item.RunID != g.cfg.RunID)) {
			return nil, harness.ErrExecutionConflict
		}
		if old, ok := seen[item.Sequence]; ok && old != item.Text {
			return nil, harness.ErrExecutionConflict
		}
		cursor = item.Sequence
	}
	var accepted []int64
	for _, item := range items {
		if _, ok := seen[item.Sequence]; !ok {
			ev := session.NewEvent(ctx, ctx.InvocationID())
			ev.Author = "user"
			ev.Branch = ctx.Branch()
			ev.Content = genai.NewContentFromText(item.Text, genai.RoleUser)
			ev.Actions.StateDelta[key] = strconv.FormatInt(item.Sequence, 10)
			if err := g.cfg.Sessions.AppendEvent(ctx, g.native, ev); err != nil {
				return nil, err
			}
			req.Contents = append(req.Contents, ev.Content)
		}
		if item.Status == "accepted" {
			accepted = append(accepted, item.Sequence)
		}
	}
	return func() error {
		if len(accepted) > 0 {
			if feed.Applied == nil {
				return harness.ErrExecutionConflict
			}
			if err := feed.Applied(ctx, accepted); err != nil {
				return err
			}
		}
		g.cursor = cursor
		return nil
	}, nil
}

// Check before opening an approval and at actual dispatch. The latter must
// also carry the marker into the host's atomic grant/receipt transaction.
func steeringFence(ctx context.Context) (context.Context, error) {
	feed, _, ok := steeringFeed(ctx)
	if !ok || feed.Pending == nil {
		return ctx, nil
	}
	pending, err := feed.Pending(ctx)
	if err != nil {
		return ctx, err
	}
	if pending {
		return ctx, interaction.ErrSteered
	}
	return interaction.WithSteeringFence(ctx), nil
}

func (g *Guard) stopForSteering(ctx context.Context, c call, reserved bool) (map[string]any, error) {
	message := interaction.ErrSteered.Error()
	c.content = []harness.Content{{Type: "text", Text: message}}
	c.receipt = &harness.ToolReceipt{State: harness.ReceiptNotExecuted, FailureCode: "steered", Error: message, AgentRecoverable: true}
	cleanup := context.WithoutCancel(ctx)
	var err error
	if reserved {
		err = g.settleTool(cleanup, c)
	}
	if err = errors.Join(err, g.emit(cleanup, c, "tool_end", "failed")); err != nil {
		return nil, g.fail(err)
	}
	return map[string]any{"error": message}, nil
}
