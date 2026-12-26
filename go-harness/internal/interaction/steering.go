package interaction

import (
	"context"
	"errors"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

// SteeringFeed is installed only by the owning foreground execution lease.
// The cursor is persisted in native agent state alongside its messages.
type SteeringFeed struct {
	Pending func(context.Context) (bool, error)
	Read    func(context.Context, int64) ([]harness.SteeringRecord, error)
	Applied func(context.Context, []int64) error
}

var ErrSteered = errors.New("tool not executed because newer user instructions are pending")

type dispatchKey struct{}

func WithSteeringFence(ctx context.Context) context.Context {
	return context.WithValue(ctx, dispatchKey{}, true)
}
func SteeringFenced(ctx context.Context) bool { return ctx.Value(dispatchKey{}) == true }

type steeringKey struct{}

func WithSteering(ctx context.Context, feed SteeringFeed) context.Context {
	return context.WithValue(ctx, steeringKey{}, feed)
}

func Steering(ctx context.Context) (SteeringFeed, bool) {
	feed, ok := ctx.Value(steeringKey{}).(SteeringFeed)
	return feed, ok
}
