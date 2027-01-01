package background

import (
	"context"
	"errors"
	"fmt"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

// CheckpointsForAttempt returns the native runner store. Writes are staged;
// lifecycle hooks persist them only after cleanup in the final task transaction.
func (s *Service) CheckpointsForAttempt() checkpointDispatcher {
	return checkpointDispatcher{service: s}
}

type checkpointDispatcher struct{ service *Service }

func (c checkpointDispatcher) authorized(ctx context.Context, key string) (*attemptState, error) {
	v, ok := ctx.Value(attemptContextKey{}).(*attemptContext)
	if !ok || v == nil || v.state == nil {
		return nil, harness.ErrPermissionDenied
	}
	if key != v.state.scope.Binding.TaskID+"/checkpoint" {
		return nil, harness.ErrPermissionDenied
	}
	return v.state, nil
}
func (c checkpointDispatcher) Get(ctx context.Context, key string) ([]byte, bool, error) {
	state, err := c.authorized(ctx, key)
	if err != nil {
		return nil, false, err
	}
	if err = c.service.CheckEffect(ctx); err != nil {
		return nil, false, err
	}
	state.mu.Lock()
	write, ok := state.writes[key]
	state.mu.Unlock()
	if ok {
		if write.Delete {
			return nil, false, nil
		}
		return append([]byte(nil), write.Data...), true, nil
	}
	return c.service.store.Get(ctx, key)
}
func (c checkpointDispatcher) Set(ctx context.Context, key string, data []byte) error {
	return c.stage(ctx, key, checkpointWrite{Data: append([]byte(nil), data...)})
}
func (c checkpointDispatcher) Delete(ctx context.Context, key string) error {
	return c.stage(ctx, key, checkpointWrite{Delete: true})
}
func (c checkpointDispatcher) stage(ctx context.Context, key string, write checkpointWrite) error {
	state, err := c.authorized(ctx, key)
	if err != nil {
		return err
	}
	if len(write.Data) > c.service.config.MaxCheckpointBytes {
		return fmt.Errorf("background: checkpoint exceeds %d bytes", c.service.config.MaxCheckpointBytes)
	}
	tx, err := c.service.store.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = c.service.checkChildTx(ctx, tx, state.scope, true); err != nil {
		return err
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	// Once executeADK has selected the resume address, even the cleanup
	// window must not allow a stale callback to replace the staged bytes.
	if state.ready || state.adkClosed {
		return errors.New("background: checkpoint write after attempt cleanup")
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	state.writes[key] = write
	return nil
}
