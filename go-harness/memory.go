package deerflow

import (
	"context"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

// ImportDeerMem imports one explicitly selected legacy memory.json into an
// attached scope. The caller chooses the destination; hashed Python buckets
// are never reverse-mapped to a workspace or user implicitly.
func (c *Client) ImportDeerMem(ctx context.Context, sessionID string, kind harness.MemoryScope, raw []byte) (harness.LegacyImportReport, error) {
	done, err := c.operation()
	if err != nil {
		return harness.LegacyImportReport{}, err
	}
	defer done()
	return c.service.ImportDeerMem(ctx, c.owner, sessionID, kind, raw)
}

// FlushMemory retains the error-only API. An incomplete asynchronous barrier
// returns *harness.MemoryFlushError, inspectable with errors.Is/errors.As.
func (c *Client) FlushMemory(ctx context.Context, sessionID string) error {
	done, err := c.operation()
	if err != nil {
		return err
	}
	defer done()
	return c.service.FlushMemory(ctx, c.owner, sessionID)
}

func (c *Client) FlushMemoryWithStatus(ctx context.Context, sessionID string) (harness.MemoryFlushStatus, error) {
	done, err := c.operation()
	if err != nil {
		return harness.MemoryFlushStatus{}, err
	}
	defer done()
	return c.service.FlushMemoryWithStatus(ctx, c.owner, sessionID)
}

// PreviewMemorySleep returns a read-only review of the current scope.
func (c *Client) PreviewMemorySleep(ctx context.Context, sessionID string, kind harness.MemoryScope) (harness.MemorySleepPreview, error) {
	done, err := c.operation()
	if err != nil {
		return harness.MemorySleepPreview{}, err
	}
	defer done()
	return c.service.PreviewMemorySleep(ctx, c.owner, sessionID, kind)
}

// ConfirmMemorySleep archives one reviewed candidate if its preview is still current.
func (c *Client) ConfirmMemorySleep(ctx context.Context, sessionID string, kind harness.MemoryScope, revision int64, item harness.MemorySleepCandidate) error {
	done, err := c.operation()
	if err != nil {
		return err
	}
	defer done()
	return c.service.ConfirmMemorySleep(ctx, c.owner, sessionID, kind, revision, item)
}

// SetMemoryExpiry sets an explicit expiration on the current fact head.
// Pass a zero time to revoke it before archiving.
func (c *Client) SetMemoryExpiry(ctx context.Context, sessionID string, kind harness.MemoryScope, id string, revision int64, expires time.Time) error {
	done, err := c.operation()
	if err != nil {
		return err
	}
	defer done()
	return c.service.SetMemoryExpiry(ctx, c.owner, sessionID, kind, id, revision, expires)
}

// MemoryFacts lists descriptive facts in one attached scope. Memory operations
// hold the same foreground slot as prompts, preserving a run's selected view.
func (c *Client) MemoryFacts(ctx context.Context, sessionID string, kind harness.MemoryScope, after string, limit int) (harness.MemoryPage, error) {
	done, err := c.operation()
	if err != nil {
		return harness.MemoryPage{}, err
	}
	defer done()
	return c.service.MemoryFacts(ctx, c.owner, sessionID, kind, after, limit)
}

func (c *Client) SearchMemory(ctx context.Context, sessionID string, kind harness.MemoryScope, query string, limit int) ([]harness.MemoryFact, error) {
	done, err := c.operation()
	if err != nil {
		return nil, err
	}
	defer done()
	return c.service.SearchMemory(ctx, c.owner, sessionID, kind, query, limit)
}

func (c *Client) MemoryFact(ctx context.Context, sessionID string, kind harness.MemoryScope, id string) (harness.MemoryFact, error) {
	done, err := c.operation()
	if err != nil {
		return harness.MemoryFact{}, err
	}
	defer done()
	return c.service.MemoryFact(ctx, c.owner, sessionID, kind, id)
}

func (c *Client) CreateMemoryFact(ctx context.Context, sessionID string, kind harness.MemoryScope, candidate harness.MemoryCandidate) (harness.MemoryFact, error) {
	done, err := c.operation()
	if err != nil {
		return harness.MemoryFact{}, err
	}
	defer done()
	return c.service.CreateMemoryFact(ctx, c.owner, sessionID, kind, candidate)
}

func (c *Client) ReplaceMemoryFact(ctx context.Context, sessionID string, kind harness.MemoryScope, id string, expectedRevision int64, candidate harness.MemoryCandidate) (harness.MemoryFact, error) {
	done, err := c.operation()
	if err != nil {
		return harness.MemoryFact{}, err
	}
	defer done()
	return c.service.ReplaceMemoryFact(ctx, c.owner, sessionID, kind, id, expectedRevision, candidate)
}

func (c *Client) DeleteMemoryFact(ctx context.Context, sessionID string, kind harness.MemoryScope, id string, expectedRevision int64) error {
	done, err := c.operation()
	if err != nil {
		return err
	}
	defer done()
	return c.service.DeleteMemoryFact(ctx, c.owner, sessionID, kind, id, expectedRevision)
}

func (c *Client) ClearMemory(ctx context.Context, sessionID string, kind harness.MemoryScope, expectedScopeRevision int64) (int, error) {
	done, err := c.operation()
	if err != nil {
		return 0, err
	}
	defer done()
	return c.service.ClearMemory(ctx, c.owner, sessionID, kind, expectedScopeRevision)
}

func (c *Client) PromoteMemoryFact(ctx context.Context, sessionID string, kind harness.MemoryScope, id string, expectedRevision int64) (harness.MemoryFact, error) {
	done, err := c.operation()
	if err != nil {
		return harness.MemoryFact{}, err
	}
	defer done()
	return c.service.PromoteMemoryFact(ctx, c.owner, sessionID, kind, id, expectedRevision)
}
