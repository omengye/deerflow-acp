package deerflow

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/channels"
)

func TestDesktopDeleteAfterFeishuFollowupWaitsForMemoryExtraction(t *testing.T) {
	// Allow both turns and memory jobs to finish under -race. The cancelled
	// delete below still has its own short deadline.
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	extracting, reply := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(reply) })
	var calls atomic.Int32
	c, workspace, cfg := memoryStage0ConfiguredClient(t, Config{MemorySingleUser: true, MemoryExtraction: true}, func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1, 2:
			memoryStage0Completion(t, w, "done", "", nil)
			return
		case 4:
			close(extracting)
			select {
			case <-reply:
			case <-r.Context().Done():
				return
			}
		}
		memoryStage0Completion(t, w, stage3Raw(t), "", nil)
	})
	setupFeedbackPlugin(t, c, workspace.CWD, t.TempDir(), "summary", "feishu")
	status, err := c.channels.Status(ctx, "native-test")
	if err != nil {
		t.Fatal(err)
	}
	d := channels.Dispatch{Instance: "native-test", Revision: status.(map[string]any)["revision"].(int64), Account: "bot", Conversation: "chat", Sender: "alice", MessageID: "question", Workspace: workspace.CWD}
	db := c.store.DB()
	if _, err := db.ExecContext(ctx, `INSERT INTO harness_channel_messages(instance,account,id,conversation,sender,context,text,status,client_id,workspace,created_ms)
		VALUES(?,?,?,?,?,'','我在北京','running','reply',?,1)`, d.Instance, d.Account, d.MessageID, d.Conversation, d.Sender, d.Workspace); err != nil {
		t.Fatal(err)
	}
	first, err := c.channelRun(channels.WithDispatch(ctx, d), "", d.Workspace, "我在北京", harness.ApprovalAuto, func(id string) error {
		_, err := db.ExecContext(ctx, `INSERT INTO harness_channel_threads VALUES(?,?,?,?,?,?)`, d.Instance, d.Account, d.Conversation, d.Sender, d.Workspace, id)
		return err
	})
	if err != nil || first.Status != "completed" {
		t.Fatalf("Feishu turn: %+v, %v", first, err)
	}
	if _, err = db.ExecContext(ctx, `UPDATE harness_channel_messages SET status='sent',session_id=? WHERE instance=? AND account=? AND id=?`, first.SessionID, d.Instance, d.Account, d.MessageID); err != nil {
		t.Fatal(err)
	}
	if _, err = c.LoadSession(ctx, first.SessionID, d.Workspace, true, nil); err != nil {
		t.Fatal(err)
	}
	second, err := c.Run(ctx, first.SessionID, []harness.Content{{Type: "text", Text: "我在北京工作"}}, nil, nil)
	if err != nil || second.Execution == nil || second.Execution.Status != harness.ExecutionCompleted || second.Execution.RunID == first.RunID {
		t.Fatalf("desktop follow-up: %+v, %v", second, err)
	}
	extractor := stage3Extractor(t, cfg)
	for _, run := range []string{first.RunID, second.Execution.RunID} {
		job, err := c.service.Memory.ClaimJob(ctx)
		if err != nil || job.RunID != run || job.SessionID != first.SessionID {
			t.Fatalf("memory job for %s: %+v, %v", run, job, err)
		}
		if run == first.RunID {
			if err := c.processMemoryJob(ctx, extractor, job); err != nil {
				t.Fatal(err)
			}
			continue
		}
		processed := make(chan error, 1)
		go func() { processed <- c.processMemoryJob(ctx, extractor, job) }()
		defer func() {
			release()
			if err := <-processed; err != nil {
				t.Errorf("desktop turn memory extraction: %v", err)
			}
		}()
	}
	select {
	case <-extracting:
	case <-ctx.Done():
		t.Fatal("desktop turn memory request did not reach the model")
	}
	// A cancelled deletion leaves this same connection able to retry after the
	// response arrives. Keep the model request open across both delete calls.
	short, stop := context.WithTimeout(ctx, 100*time.Millisecond)
	_, err = c.service.DeleteAttachedSession(short, c.owner, first.SessionID)
	stop()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("delete while memory still running: %v", err)
	}
	if err := c.service.Coordinator.Authorize(first.SessionID, c.owner); err != nil {
		t.Fatalf("cancelled delete lost the desktop attachment: %v", err)
	}
	deleted := make(chan error, 1)
	go func() {
		_, err := c.service.DeleteAttachedSession(ctx, c.owner, first.SessionID)
		deleted <- err
	}()
	poll := time.NewTicker(time.Millisecond)
	defer poll.Stop()
	for c.service.Coordinator.Activity().Phases[first.SessionID] != "running" {
		select {
		case err := <-deleted:
			t.Fatalf("delete returned before the memory request settled: %v", err)
		case <-ctx.Done():
			t.Fatal("delete did not acquire the idle desktop attachment")
		case <-poll.C:
		}
	}
	release()
	select {
	case err := <-deleted:
		if err != nil {
			t.Fatalf("delete after memory settlement: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("delete did not finish after the memory request settled")
	}
	var remaining int
	if err = db.QueryRowContext(ctx, `SELECT count(*) FROM harness_sessions WHERE id=?`, first.SessionID).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("deleted session still present: %d, %v", remaining, err)
	}
}
