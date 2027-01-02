package googleadk

import (
	"context"
	"errors"
	"iter"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/continuation"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/guard"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/provider"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/plugin"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
)

// Only a rejection before any output or tool call permits this one retry.
// Let the original iterator finish first, including its accounting callbacks.
// The next native runner keeps the persisted user message, host ledger and
// tail-retention policy. ADK owns window selection and summary persistence.
func compactRejectedPrompt(ctx context.Context, first iter.Seq2[*session.Event, error], rc runner.Config, b Binding, cfg agent.RunConfig, g *guard.Guard) iter.Seq2[*session.Event, error] {
	return func(yield func(*session.Event, error) bool) {
		var rejected error
		emitted := false
		for ev, err := range first {
			if ev == nil && !emitted && rejected == nil &&
				(provider.ContextRejected(err) || (errors.Is(err, harness.ErrContextLimit) && g.ConsumeLocalContextOverflow())) {
				rejected = err
				continue
			}
			if rejected != nil {
				yield(nil, errors.Join(rejected, err))
				return
			}
			emitted = true
			if !yield(ev, err) {
				return
			}
		}
		if rejected == nil {
			return
		}
		if ctx.Err() != nil || g.Err() != nil {
			yield(nil, errors.Join(rejected, ctx.Err(), g.Err()))
			return
		}
		check, err := plugin.New(plugin.Config{Name: "deerflow_compaction_retry", BeforeRunCallback: g.BindCompactionRetry})
		if err != nil {
			yield(nil, err)
			return
		}
		rc.PluginConfig.Plugins = append([]*plugin.Plugin{check}, rc.PluginConfig.Plugins...)
		forced := *rc.Compaction
		// ADK protects the current invocation's first question. The retry
		// has a different invocation ID, so keep the entire original user turn,
		// shrinking EventRetentionSize down to that turn tail if needed when
		// short sessions overflow KeepRecentMessages.
		retain := g.PromptTailSize()
		if retain == 0 {
			yield(nil, rejected)
			return
		}
		forced.EventRetentionSize = retain
		forced.TokenThreshold = 1
		rc.Compaction = &forced
		retry, err := continuation.New(rc)
		if err != nil {
			yield(nil, err)
			return
		}
		retry.Run(ctx, b.UserID, b.NativeSessionID, nil, cfg)(yield)
	}
}
