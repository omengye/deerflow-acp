package interaction

import "context"

type toolCallKey struct{}

// WithToolCallID propagates the engine-owned ID through derived tool contexts.
func WithToolCallID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, toolCallKey{}, id)
}

// ToolCallID keeps legacy callers on their native engine context until all
// registered tools have migrated to the host-provided call identity.
func ToolCallID(ctx context.Context, fallback func(context.Context) string) string {
	if id, ok := ctx.Value(toolCallKey{}).(string); ok {
		return id
	}
	if fallback != nil {
		return fallback(ctx)
	}
	return ""
}

// PendingTaskWait carries an authenticated task dependency to a host adapter.
// It never contains an approval, model-provided result or resumable payload.
type PendingTaskWait struct{ Wait TaskWait }

func (*PendingTaskWait) Error() string { return "background task is not ready" }

type confirmedCallKey struct{}
type confirmedCall struct{ name, args string }

// WithConfirmedCall binds an engine-approved call to the exact arguments
// checked by admission. A model-provided field cannot create this evidence.
func WithConfirmedCall(ctx context.Context, name, args string) context.Context {
	return context.WithValue(ctx, confirmedCallKey{}, confirmedCall{name, args})
}

func IsConfirmedCall(ctx context.Context, name, args string) bool {
	v, ok := ctx.Value(confirmedCallKey{}).(confirmedCall)
	return ok && v == (confirmedCall{name, args})
}
