package runtime

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/session"
)

// A lost insertion reply can close the transport between the durable input
// commit and the first Eino interrupt. Give only this original Team attempt a
// bounded opportunity to persist that interrupt. Never launch another prompt.
// Permission, tool execution and all subsequent attempts keep the live owner.
const teamCheckpointGrace = 2 * time.Second

func teamAdmissionContext(parent context.Context, grace time.Duration) (context.Context, func()) {
	base := context.WithoutCancel(parent)
	release := func() {}
	if deadline, ok := parent.Deadline(); ok {
		base, release = context.WithDeadline(base, deadline)
	}
	ctx, cancel := context.WithCancelCause(base)
	stop := context.AfterFunc(parent, func() {
		cause := context.Cause(parent)
		if errors.Is(cause, io.EOF) {
			timer := time.NewTimer(grace)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			cause = session.ErrDisconnected
		}
		cancel(cause)
	})
	return ctx, func() { stop(); cancel(context.Canceled); release() }
}

func teamAdmissionPermission(parent context.Context, approve harness.PermissionHandler) harness.PermissionHandler {
	if approve == nil {
		return nil
	}
	return func(ctx context.Context, p harness.PermissionRequest) (harness.PermissionDecision, error) {
		if err := parent.Err(); err != nil {
			return harness.PermissionCancelled, err
		}
		live, cancel := context.WithCancel(ctx)
		stop := context.AfterFunc(parent, cancel)
		defer stop()
		defer cancel()
		return approve(live, p)
	}
}

func teamAdmissionEvents(parent context.Context, emit harness.EventHandler) harness.EventHandler {
	return func(ctx context.Context, event harness.RunEvent) error {
		if event.Kind == "tool_execute" && parent.Err() != nil {
			return parent.Err()
		}
		if emit == nil {
			return nil
		}
		// The runtime has already durably appended each event. Only loss of
		// the wire for a presentation update is recoverable; never bypass
		// the execution gate, a persistence failure or explicit cancellation.
		err := emit(ctx, event)
		if event.Kind != "tool_execute" && errors.Is(context.Cause(parent), io.EOF) && err == context.Canceled {
			return nil
		}
		return err
	}
}
