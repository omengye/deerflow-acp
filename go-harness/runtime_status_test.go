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
	if got := await(); got.Revision != 2 || !got.Budget || got.Tree || got.Execution || got.Overview {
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
	if got := await(); got.Revision != 1 || !got.Budget || got.Overview || snapshot.Version != 3 || snapshot.Effective.MaxToolCalls != 3 {
		t.Fatalf("reattach notification=%+v snapshot=%+v", got, snapshot)
	}
}

func TestRuntimeStatusOverviewScopes(t *testing.T) {
	f := newAutomaticUpdatesFixture(t)
	db, feed, id := f.c.store.DB(), f.c.store.Status, f.sess.ID
	past, err := f.c.NewSession(f.ctx, f.sess.CWD)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(f.ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT OR REPLACE INTO harness_node_meta(key,value) VALUES ('personal.home.v1',
 json_object('revision',2,'main_session_id',?,'main_origin','bot','past_sessions',json_array(json_object('session_id',?))))`, id, past.ID)
	ctx, cancel := context.WithCancel(f.ctx)
	w := feed.Subscribe(id)
	changes := make(chan statusfeed.Change, 16)
	done := make(chan error, 1)
	go func() {
		done <- w.Serve(ctx, func(change statusfeed.Change) error {
			changes <- change
			return nil
		})
	}()
	defer func() { cancel(); <-done; w.Close() }()
	var revision int64
	expect := func(tree, execution, overview bool) {
		t.Helper()
		revision++
		select {
		case got := <-changes:
			want := statusfeed.Change{SessionID: id, Revision: revision, Tree: tree, Execution: execution, Overview: overview}
			if got != want {
				t.Fatalf("got %+v, want %+v", got, want)
			}
		case err := <-done:
			done <- err
			t.Fatalf("subscription failed: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatalf("no notification for revision %d", revision)
		}
	}
	expect(false, false, false)
	// Neither usage nor ordinary execution changes affect personal.today.
	exec(`BEGIN;
 INSERT INTO harness_runs(id,session_id,input_id,status,created_at,updated_at) VALUES('r',?1,'i','running','','');
 INSERT INTO harness_inputs(id,run_id,content) VALUES('i','r','[]');
 INSERT INTO harness_executions(run_id,session_id,input_id,status,version,attempt_id,attempt,root_budget_id,config,input_digest,created_at,updated_at)
 VALUES ('r',?1,'i','running',1,'a',1,'root','{}','digest','','');
 COMMIT;`, id)
	expect(true, true, false)
	feed.ActivityChanged(id)
	expect(true, false, false)
	feed.ExecutionChanged(id)
	expect(false, true, false)
	exec(`UPDATE harness_executions SET status='waiting_input',version=version+1 WHERE run_id='r'`)
	expect(false, true, true)
	exec(`UPDATE harness_executions SET status='resuming',version=version+1 WHERE run_id='r'`)
	expect(false, true, true)
	exec(`UPDATE harness_executions SET status='running',blocked_reason='review',version=version+1 WHERE run_id='r'`)
	expect(false, true, true)
	exec(`UPDATE harness_executions SET blocked_reason='',version=version+1 WHERE run_id='r'`)
	expect(false, true, true)
	exec(`UPDATE harness_executions SET status='completed',version=version+1 WHERE run_id='r'`)
	expect(false, true, false)
	feed.ExternalChanged(id)
	expect(true, false, true)
	feed.ExternalChanged(past.ID)
	expect(false, false, true)
	// The current Bot must see its detached topic's schedule changes, even
	// after the physical SQLite connection has been replaced.
	db.SetMaxIdleConns(0)
	db.SetMaxIdleConns(1)
	exec(`INSERT INTO harness_schedules(id,spec,paused,next_ms) VALUES('p',json_object('source',json_object('kind','desktop','session_id',?)),1,0)`, past.ID)
	exec(`INSERT INTO harness_schedule_occurrences(id,schedule_id,due_ms,status) VALUES('o','p',1,'running')`)
	expect(false, false, true)
	exec(`UPDATE harness_schedule_occurrences SET status='completed' WHERE id='o'`)
	expect(false, false, true)
	exec(`UPDATE harness_schedules SET pause_reason='needs_attention' WHERE id='p'`)
	expect(false, false, true)
	exec(`UPDATE harness_schedule_occurrences SET is_read=1 WHERE id='o'`)
	exec(`INSERT INTO harness_schedules(id,spec,paused,next_ms) VALUES('foreign',json_object('source',json_object('kind','wechat','session_id',?)),1,0)`, id)
	exec(`INSERT INTO harness_schedule_occurrences(id,schedule_id,due_ms,status) VALUES('x','foreign',2,'completed')`)
	exec(`BEGIN; UPDATE harness_schedule_occurrences SET status='failed' WHERE id='o'; ROLLBACK;`)
	select {
	case got := <-changes:
		t.Fatalf("unrelated or rolled back event: %+v", got)
	case <-time.After(350 * time.Millisecond):
	}
}
