package deerflow

import (
	"context"
	"slices"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/acp/delivery"
)

func (h *backgroundHost) TaskTree(ctx context.Context, actor harness.TaskActor, query harness.TaskTreeQuery) (harness.TaskTreePage, error) {
	page, err := h.runtime.TaskTree(ctx, actor, query)
	if err != nil {
		return page, err
	}
	for i := range page.Nodes {
		if err = h.externalActivity(ctx, actor, &page.Nodes[i]); err != nil {
			return harness.TaskTreePage{}, err
		}
	}
	return page, nil
}

func (h *backgroundHost) TaskTreeNode(ctx context.Context, actor harness.TaskActor, rootID, nodeID string) (harness.TaskTreeNode, error) {
	n, err := h.runtime.TaskTreeNode(ctx, actor, rootID, nodeID)
	if err == nil {
		err = h.externalActivity(ctx, actor, &n)
	}
	return n, err
}

func (h *backgroundHost) externalActivity(ctx context.Context, actor harness.TaskActor, n *harness.TaskTreeNode) error {
	if n.Mode != "background" || n.TaskID == "" || n.External == nil {
		return nil
	}
	h.projectExternalPermission(n)
	summary, err := delivery.Summary(h.dataDir, n.RootSessionID, n.TaskID)
	if err != nil {
		return err
	}
	if summary != nil {
		n.External = summary
	}
	if !slices.Contains(n.AllowedActions, "resume") {
		return nil
	}
	pending, err := h.unconfirmedExternalRun(ctx, actor, n.TaskID)
	if err != nil {
		return err
	}
	if pending != nil {
		n.AllowedActions = slices.DeleteFunc(n.AllowedActions, func(action string) bool { return action == "resume" })
		if n.Waiting != nil {
			n.Waiting.Resumable = false
		}
	}
	return nil
}

func (h *backgroundHost) CancelTaskTree(ctx context.Context, actor harness.TaskActor, request harness.TaskTreeCancelRequest) (out harness.TaskTreeNode, err error) {
	defer func() { err = backgroundAPIError(err) }()
	return h.runtime.CancelTaskTree(ctx, actor, request)
}

var _ harness.TaskTreeController = (*backgroundHost)(nil)
var _ harness.TaskTreeCanceller = (*backgroundHost)(nil)

// TaskTree returns a live page of root and logical role nodes. Resume attempts
// retain logical identity. Finish pagination before pruning a cached tree.
func (c *Client) TaskTree(ctx context.Context, sessionID string, query harness.TaskTreeQuery) (harness.TaskTreePage, error) {
	actor, done, err := c.backgroundOperation(sessionID)
	if err != nil {
		return harness.TaskTreePage{}, err
	}
	defer done()
	return c.background.TaskTree(ctx, actor, query)
}

func (c *Client) TaskTreeNode(ctx context.Context, sessionID, rootID, nodeID string) (harness.TaskTreeNode, error) {
	actor, done, err := c.backgroundOperation(sessionID)
	if err != nil {
		return harness.TaskTreeNode{}, err
	}
	defer done()
	return c.background.TaskTreeNode(ctx, actor, rootID, nodeID)
}

// CancelTaskTree persistently stops a node and its descendants. A root node
// stops the whole tree, including descendants absent from the caller's cache.
// ExpectedVersion must match the inspected node; cancellation may still be
// draining when the returned node is read.
func (c *Client) CancelTaskTree(ctx context.Context, sessionID string, request harness.TaskTreeCancelRequest) (harness.TaskTreeNode, error) {
	actor, done, err := c.backgroundOperation(sessionID)
	if err != nil {
		return harness.TaskTreeNode{}, err
	}
	defer done()
	return c.background.CancelTaskTree(ctx, actor, request)
}
