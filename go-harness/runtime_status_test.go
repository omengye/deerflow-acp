package deerflow

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	bt "github.com/cloudwego/eino/adk/backgroundtask"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/statusfeed"
)

func TestRuntimeStatusSnapshotIncludesChildCompletedWhileDetached(t *testing.T) {
	gate := make(chan struct{})
	releaseChild := sync.OnceFunc(func() { close(gate) })
	f := automaticUpdatesFixture(t, false, gate)
	defer releaseChild()
	if err := f.c.CloseSession(f.ctx, f.sess.ID); err != nil {
		t.Fatal(err)
	}
	peer := connectBackgroundACPWithStatus(t, f.ctx, f.c, func(_ context.Context, method string, _ json.RawMessage) (any, error) {
		if method == "session/request_permission" {
			return map[string]any{"outcome": map[string]string{"outcome": "selected", "optionId": "allow_once"}}, nil
		}
		return nil, nil
	}, true)
	params := map[string]any{"sessionId": f.sess.ID, "cwd": f.sess.CWD, "mcpServers": []any{}}
	if err := peer.Call(f.ctx, "session/load", params, nil); err != nil {
		t.Fatal(err)
	}
	var parent continuationACPResponse
	if err := peer.Call(f.ctx, "session/prompt", map[string]any{"sessionId": f.sess.ID, "prompt": []harness.Content{{Type: "text", Text: "delegate then write"}}}, &parent); err != nil {
		t.Fatal(err)
	}
	execution := parent.Meta.Deerflow.Execution
	if execution == nil || len(execution.WaitingTasks) != 1 {
		t.Fatalf("expected the parent to be waiting on its child: %+v", execution)
	}
	if err := peer.Call(f.ctx, "session/close", params, nil); err != nil {
		t.Fatal(err)
	}
	releaseChild()
	// Wait on the test host, with no desktop attachment or ACP queries.
	wait := &bt.WaitForTaskVersionRequest{TaskID: execution.WaitingTasks[0]}
	for {
		child, err := f.c.store.Tasks().WaitForTaskVersion(f.ctx, wait)
		if err != nil {
			t.Fatal(err)
		}
		if child.Status == bt.StatusCompleted {
			break
		}
		if child.Status != bt.StatusPending && child.Status != bt.StatusRunning {
			t.Fatalf("detached child ended in %s", child.Status)
		}
		wait.AfterVersion = child.Version
	}
	if err := peer.Call(f.ctx, "session/load", params, nil); err != nil {
		t.Fatal(err)
	}
	var page harness.TaskTreePage
	if err := peer.Call(f.ctx, "_deerflow/tasks/tree", map[string]string{"sessionId": f.sess.ID}, &page); err != nil {
		t.Fatal(err)
	}
	for _, node := range page.Nodes {
		if node.TaskID == wait.TaskID && node.Status == "completed" {
			return
		}
	}
	t.Fatalf("reattached snapshot missing completed child: %+v", page.Nodes)
}

func TestRuntimeStatusBudgetRollbackAndReconnect(t *testing.T) {
	f := newAutomaticUpdatesFixture(t)
	if err := f.c.CloseSession(f.ctx, f.sess.ID); err != nil {
		t.Fatal(err)
	}
	changes := make(chan statusfeed.Change, 8)
	handler := func(_ context.Context, method string, raw json.RawMessage) (any, error) {
		if method == "_deerflow/runtime/status_changed" {
			var change statusfeed.Change
			if err := json.Unmarshal(raw, &change); err != nil {
				return nil, err
			}
			changes <- change
		}
		return nil, nil
	}
	peer := connectBackgroundACPWithStatus(t, f.ctx, f.c, handler, true)
	params := map[string]any{"sessionId": f.sess.ID, "cwd": f.sess.CWD, "mcpServers": []any{}}
	await := func() statusfeed.Change {
		t.Helper()
		select {
		case got := <-changes:
			if got.SessionID != f.sess.ID {
				t.Fatalf("notice for wrong session: %+v", got)
			}
			return got
		case <-time.After(5 * time.Second):
			t.Fatal("no runtime status notification")
			return statusfeed.Change{}
		}
	}
	if err := peer.Call(f.ctx, "session/load", params, nil); err != nil {
		t.Fatal(err)
	}
	if got := await(); got.Revision != 1 {
		t.Fatalf("initial revision: %+v", got)
	}
	// Exercise a replacement of the physical SQLite writer while subscribed.
	db := f.c.store.DB()
	db.SetMaxIdleConns(0)
	db.SetMaxIdleConns(1)
	request := harness.SessionBudgetRequest{SessionID: f.sess.ID, ExpectedVersion: 1, OperationID: "first", Limits: harness.TaskBudget{MaxToolCalls: 4}}
	if err := peer.Call(f.ctx, "_deerflow/session/budget/set", request, nil); err != nil {
		t.Fatal(err)
	}
	if got := await(); got.Revision != 2 || !got.Budget || got.Tree || got.Execution {
		t.Fatalf("budget-only change: %+v", got)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("DELETE FROM harness_session_budget_changes WHERE session_id=?", f.sess.ID); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-changes:
		t.Fatalf("idle/rolled-back change was published: %+v", got)
	case <-time.After(350 * time.Millisecond):
	}
	if err := peer.Call(f.ctx, "session/close", params, nil); err != nil {
		t.Fatal(err)
	}
	legacy := connectBackgroundACP(t, f.ctx, f.c, handler)
	if err := legacy.Call(f.ctx, "session/load", params, nil); err != nil {
		t.Fatal(err)
	}
	request.ExpectedVersion, request.OperationID, request.Limits.MaxToolCalls = 2, "offline", 3
	if err := legacy.Call(f.ctx, "_deerflow/session/budget/set", request, nil); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Call(f.ctx, "session/close", params, nil); err != nil {
		t.Fatal(err)
	}
	if err := peer.Call(f.ctx, "session/load", params, nil); err != nil {
		t.Fatal(err)
	}
	var snapshot harness.SessionBudget
	if err := peer.Call(f.ctx, "_deerflow/session/budget/get", map[string]string{"sessionId": f.sess.ID}, &snapshot); err != nil {
		t.Fatal(err)
	}
	if got := await(); got.Revision != 1 || !got.Budget || snapshot.Version != 3 || snapshot.Effective.MaxToolCalls != 3 {
		t.Fatalf("reattach notification=%+v snapshot=%+v", got, snapshot)
	}
}
