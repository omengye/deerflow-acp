package runtime

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/session"
)

func TestTeamAdmissionGraceIsBoundedAndDoesNotAuthorize(t *testing.T) {
	parent, disconnect := context.WithCancelCause(WithTransportCancellation(t.Context()))
	first, release := teamAdmissionContext(parent, 100*time.Millisecond)
	defer release()
	var calls int
	events := teamAdmissionEvents(parent, func(context.Context, harness.RunEvent) error {
		calls++
		return context.Canceled
	})
	if err := events(first, harness.RunEvent{Kind: "text_delta"}); !errors.Is(err, context.Canceled) {
		t.Fatal("a live event error was suppressed")
	}
	disconnect(io.EOF)
	if first.Err() != nil || events(first, harness.RunEvent{Kind: "tool_start"}) != nil {
		t.Fatal("unable to save the first checkpoint after disconnect")
	}
	if err := events(first, harness.RunEvent{Kind: "tool_execute"}); err == nil || calls != 2 {
		t.Fatalf("disconnected tool gate: calls=%d err=%v", calls, err)
	}
	permission := teamAdmissionPermission(parent, func(context.Context, harness.PermissionRequest) (harness.PermissionDecision, error) {
		t.Fatal("disconnected approval was consumed")
		return harness.PermissionCancelled, nil
	})
	if decision, err := permission(first, harness.PermissionRequest{}); decision != harness.PermissionCancelled || err == nil {
		t.Fatalf("disconnected approval: %s %v", decision, err)
	}
	failed := errors.New("publication failed")
	publish := teamAdmissionEvents(parent, func(context.Context, harness.RunEvent) error { return errors.Join(failed, context.Canceled) })
	if err := publish(first, harness.RunEvent{Kind: "tool_start"}); !errors.Is(err, failed) {
		t.Fatalf("lost non-transport error: %v", err)
	}
	select {
	case <-first.Done():
		if !errors.Is(context.Cause(first), session.ErrDisconnected) {
			t.Fatal(context.Cause(first))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("disconnected attempt retained")
	}
}

func TestTeamAdmissionDoesNotDeferCancellation(t *testing.T) {
	for _, cause := range []error{session.ErrExplicitCancel, context.Canceled, context.DeadlineExceeded} {
		parent, cancel := context.WithCancelCause(t.Context())
		first, release := teamAdmissionContext(parent, time.Minute)
		cancel(cause)
		select {
		case <-first.Done():
			if !errors.Is(context.Cause(first), cause) {
				t.Fatal(context.Cause(first))
			}
		case <-time.After(2 * time.Second):
			t.Fatal("cancellation deferred")
		}
		release()
	}
}
