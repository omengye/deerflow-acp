package eino

import (
	"context"
	"errors"
	"testing"

	"github.com/cloudwego/eino/adk"
	"github.com/omengye/deerflow-acp/go-harness/internal/budget"
	"github.com/omengye/deerflow-acp/go-harness/internal/interaction"
)

type steeringAttemptProbe struct {
	adk.ResumableAgent
	run, resume context.Context
}

func (p *steeringAttemptProbe) Run(ctx context.Context, _ *adk.AgentInput, _ ...adk.AgentRunOption) *adk.AsyncIterator[*adk.AgentEvent] {
	p.run = ctx
	return nil
}

func (p *steeringAttemptProbe) Resume(ctx context.Context, _ *adk.ResumeInfo, _ ...adk.AgentRunOption) *adk.AsyncIterator[*adk.AgentEvent] {
	p.resume = ctx
	return nil
}

func TestTaskSteeringBindsOnlyWorkerModelAcrossRunAndResume(t *testing.T) {
	preparation, cancel := context.WithCancel(t.Context())
	preparation = interaction.WithSteering(preparation, interaction.SteeringFeed{})
	preparation = interaction.WithTaskSteering(preparation, interaction.SteeringFeed{
		Pending: func(context.Context) (bool, error) { return true, nil },
	})
	probe := &steeringAttemptProbe{}
	agent := BindExecutionAttempt(preparation, probe, ExecutionHooks{}, budget.Scope{})
	cancel()
	agent.Run(t.Context(), nil)
	agent.Resume(t.Context(), nil)
	for mode, ctx := range map[string]context.Context{"run": probe.run, "resume": probe.resume} {
		if ctx == nil || ctx.Err() != nil {
			t.Fatalf("%s inherited preparation cancellation", mode)
		}
		if _, ok := interaction.Steering(ctx); ok {
			t.Fatalf("%s inherited foreground steering", mode)
		}
		_, cursor, key, ok, err := modelSteeringFeed(ctx)
		if err != nil || !ok || cursor != taskSteeringCursorKey || key != taskSteeringSequenceKey {
			t.Fatalf("%s missing task feed: %v %v", mode, ok, err)
		}
		delegated := context.WithValue(ctx, roleInvocationKey{}, "nested")
		if _, _, _, ok, err := modelSteeringFeed(delegated); err != nil || ok {
			t.Fatalf("%s exposed task steering to delegated model: %v %v", mode, ok, err)
		}
		if _, err := fenceDispatch(delegated); !errors.Is(err, errSteered) {
			t.Fatalf("%s lost pending dispatch fence: %v", mode, err)
		}
	}
}
