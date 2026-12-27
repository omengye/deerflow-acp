package harness

import "context"

// WindowStore contains aggregate observations only. These advisory caps do
// not participate in model identity, grants, metering or checkpoint digests.
type WindowStore interface {
	WindowBounds(ctx context.Context, key string) (accepted, rejected int64, err error)
	ObserveWindow(ctx context.Context, key string, tokens int64, accepted bool) error
}
