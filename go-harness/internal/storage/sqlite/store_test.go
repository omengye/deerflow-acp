package sqlite

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/sessiondb"
	bt "github.com/omengye/deerflow-acp/go-harness/internal/task"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

func testStore(t testing.TB) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "harness.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}

func TestTaskStoreConformance(t *testing.T) {
	var clocks sync.Map
	factory := func(t testing.TB) *TaskStore {
		s := testStore(t).Tasks()
		offset := new(atomic.Int64)
		s.now = func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }
		clocks.Store(s, offset)
		return s
	}
	expire := func(t testing.TB, s *TaskStore, _ *bt.Task) {
		v, _ := clocks.Load(s)
		v.(*atomic.Int64).Add(int64(time.Hour))
	}
	runTaskStoreConformance(t, taskStoreConfig{New: factory, ExpireActiveAttempt: expire})
}

func TestTaskEventConformance(t *testing.T) {
	runTaskEventStoreConformance(t, taskEventStoreConfig{New: func(t testing.TB) (*TaskStore, *TaskStore) { s := testStore(t).Tasks(); return s, s }})
}

func TestNotificationOutboxConformance(t *testing.T) {
	var clocks sync.Map
	runNotificationOutboxConformance(t, notificationOutboxConfig{
		New: func(t testing.TB) (*TaskStore, *TaskStore) {
			s := testStore(t).Tasks()
			offset := new(atomic.Int64)
			base := time.Now()
			// The upstream conformance lease is only 20 ms. Advance it explicitly
			// so package scheduling cannot expire the receipt before Ack.
			s.now = func() time.Time { return base.Add(time.Duration(offset.Load())) }
			clocks.Store(s, offset)
			return s, s
		},
		ExpireLease: func(t testing.TB, s *TaskStore, d time.Duration) {
			v, _ := clocks.Load(s)
			v.(*atomic.Int64).Add(int64(d + time.Second))
		},
	})
}

func TestNotificationWriterConformance(t *testing.T) {
	var clocks sync.Map
	runNotificationWriterConformance(t, notificationWriterConfig{
		New: func(t testing.TB) (*TaskStore, *TaskStore) {
			s := testStore(t).Tasks()
			offset := new(atomic.Int64)
			base := time.Now()
			s.now = func() time.Time { return base.Add(time.Duration(offset.Load())) }
			clocks.Store(s, offset)
			return s, s
		},
		ExpireLease: func(t testing.TB, s *TaskStore, d time.Duration) {
			v, _ := clocks.Load(s)
			v.(*atomic.Int64).Add(int64(d + time.Millisecond))
		},
		ExpireActiveAttempt: func(t testing.TB, s *TaskStore, _ *bt.Task) {
			v, _ := clocks.Load(s)
			v.(*atomic.Int64).Add(int64(time.Hour))
		},
	})
}

func TestTaskCheckpointAndOutboxLeaseReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "resume.db")
	ctx := context.Background()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	created, err := s.Tasks().Create(ctx, &bt.Create{Spec: bt.Spec{ID: "job", ExecutorKey: "worker", SessionID: "session"}, LeaseExpiryPolicy: bt.LeaseExpiryRetry})
	if err != nil {
		t.Fatal(err)
	}
	started, err := s.Tasks().Start(ctx, &bt.Revision{TaskID: "job", ExpectedVersion: created.Version})
	if err != nil {
		t.Fatal(err)
	}
	waiting, err := s.Tasks().WaitInput(ctx, &bt.Checkpoint{TaskID: "job", ExpectedVersion: started.Version, Checkpoint: []byte("tool state")})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Tasks().Resume(ctx, &bt.Resume{TaskID: "job", ExpectedVersion: waiting.Version, Data: []byte("permission")})
	if err != nil {
		t.Fatal(err)
	}
	batch, err := s.Tasks().Receive(ctx, &bt.OutboxLease{LeaseDuration: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if len(batch.Deliveries) != 1 {
		t.Fatalf("outbox entries=%d", len(batch.Deliveries))
	}
	receipt := append(bt.Receipt(nil), batch.Deliveries[0].Receipt...)
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.Tasks().Get(ctx, "job")
	if err != nil {
		t.Fatal(err)
	}
	if string(got.Checkpoint) != "tool state" || string(got.PendingResume) != "permission" || got.Status != bt.StatusPending {
		t.Fatalf("reopened task: %+v", got)
	}
	batch, err = s.Tasks().Receive(ctx, &bt.OutboxLease{LeaseDuration: time.Hour})
	if err != nil || len(batch.Deliveries) != 0 {
		t.Fatalf("reopen lost active lease: %+v %v", batch, err)
	}
	if err = s.Tasks().Ack(ctx, receipt); err != nil {
		t.Fatalf("persisted receipt rejected: %v", err)
	}
}

func TestCheckpointRoundTripAndDelete(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	if _, ok, err := s.Get(ctx, "missing"); err != nil || ok {
		t.Fatalf("missing: %v %v", ok, err)
	}
	data := []byte("checkpoint")
	if err := s.Set(ctx, "cp", data); err != nil {
		t.Fatal(err)
	}
	data[0] = 'X'
	got, ok, err := s.Get(ctx, "cp")
	if err != nil || !ok || string(got) != "checkpoint" {
		t.Fatalf("checkpoint: %q %v %v", got, ok, err)
	}
	got[0] = 'Y'
	got, _, err = s.Get(ctx, "cp")
	if err != nil || string(got) != "checkpoint" {
		t.Fatalf("alias: %q %v", got, err)
	}
	if err = s.Delete(ctx, "cp"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err = s.Get(ctx, "cp"); err != nil || ok {
		t.Fatalf("deleted: %v %v", ok, err)
	}
	if err = s.Set(ctx, "empty", nil); err != nil {
		t.Fatal(err)
	}
	if got, ok, err = s.Get(ctx, "empty"); err != nil || !ok || len(got) != 0 {
		t.Fatalf("empty: %q %v %v", got, ok, err)
	}
}

func TestConcurrentTaskClaimAcrossConnections(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shared.db")
	a, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	ctx := context.Background()
	created, err := a.Tasks().Create(ctx, &bt.Create{Spec: bt.Spec{ID: "work", ExecutorKey: "worker"}, LeaseExpiryPolicy: bt.LeaseExpiryRetry})
	if err != nil {
		t.Fatal(err)
	}
	var wins atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			store := a.Tasks()
			if i%2 == 1 {
				store = b.Tasks()
			}
			_, err := store.Start(ctx, &bt.Revision{TaskID: created.Spec.ID, ExpectedVersion: created.Version})
			if err == nil {
				wins.Add(1)
			} else if !errors.Is(err, bt.ErrVersionConflict) {
				t.Errorf("claim: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("successful claims=%d want 1", wins.Load())
	}
	got, err := b.Tasks().Get(ctx, "work")
	if err != nil {
		t.Fatal(err)
	}
	if got.Attempt != 1 || got.Version != 2 {
		t.Fatalf("invalid claimed task: %+v", got)
	}
}

func TestCrashDurability(t *testing.T) {
	const key = "DEERFLOW_SQLITE_CRASH_HELPER"
	if path := os.Getenv(key); path != "" {
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		if err = s.Set(ctx, "cp", []byte("durable")); err != nil {
			t.Fatal(err)
		}
		writeCrashSession(t, ctx, s)
		created, err := s.Tasks().Create(ctx, &bt.Create{Spec: bt.Spec{ID: "job", ExecutorKey: "worker", SessionID: "session"}, LeaseExpiryPolicy: bt.LeaseExpiryRetry})
		if err != nil {
			t.Fatal(err)
		}
		started, err := s.Tasks().Start(ctx, &bt.Revision{TaskID: "job", ExpectedVersion: created.Version})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = s.Tasks().AppendTaskEvent(ctx, &bt.ProgressWrite{TaskID: "job", Attempt: started.Attempt, EventID: "progress", Data: []byte("persisted")}); err != nil {
			t.Fatal(err)
		}
		// Abrupt exit deliberately skips Close/checkpointing the WAL.
		os.Exit(0)
	}
	path := filepath.Join(t.TempDir(), "crash.db")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(executable, "-test.run=^TestCrashDurability$")
	cmd.Env = append(os.Environ(), key+"="+path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("crash helper: %v\n%s", err, out)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	got, ok, err := s.Get(ctx, "cp")
	if err != nil || !ok || string(got) != "durable" {
		t.Fatalf("checkpoint lost: %q %v %v", got, ok, err)
	}
	checkCrashSession(t, ctx, s)
	task, err := s.Tasks().Get(ctx, "job")
	if err != nil {
		t.Fatal(err)
	}
	if task.Status != bt.StatusRunning || task.Attempt != 1 {
		t.Fatalf("task lost: %+v", task)
	}
	progress, err := s.Tasks().ListTaskEvents(ctx, &bt.ProgressFilter{TaskID: "job"})
	if err != nil || len(progress.Events) != 1 {
		t.Fatalf("progress lost: %+v %v", progress, err)
	}
	batch, err := s.Tasks().Receive(ctx, &bt.OutboxLease{LeaseDuration: time.Second})
	if err != nil || len(batch.Deliveries) != 1 {
		t.Fatalf("outbox lost: %+v %v", batch, err)
	}
}

func TestTaskWaitObservesAnotherConnection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wait.db")
	a, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	task, err := a.Tasks().Create(ctx, &bt.Create{Spec: bt.Spec{ID: "job", ExecutorKey: "worker"}, LeaseExpiryPolicy: bt.LeaseExpiryRetry})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		got, err := a.Tasks().WaitForTaskVersion(ctx, &bt.Wait{TaskID: "job", AfterVersion: task.Version})
		if err == nil && got.Status != bt.StatusRunning {
			err = fmt.Errorf("wait status: %s", got.Status)
		}
		done <- err
	}()
	if _, err = b.Tasks().Start(ctx, &bt.Revision{TaskID: "job", ExpectedVersion: task.Version}); err != nil {
		t.Fatal(err)
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
}

func TestOutboxFailureRollsBackStateAndReplay(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	installFailure := func() {
		t.Helper()
		_, err := s.DB().Exec(`CREATE TRIGGER reject_test_outbox BEFORE INSERT ON eino_task_notifications BEGIN SELECT RAISE(ABORT,'injected outbox failure'); END`)
		if err != nil {
			t.Fatal(err)
		}
	}
	removeFailure := func() {
		t.Helper()
		if _, err := s.DB().Exec("DROP TRIGGER reject_test_outbox"); err != nil {
			t.Fatal(err)
		}
	}
	req := &bt.Create{Spec: bt.Spec{ID: "job", ExecutorKey: "worker", SessionID: "session", NotifySession: true}, LeaseExpiryPolicy: bt.LeaseExpiryRetry}
	installFailure()
	if _, err := s.Tasks().Create(ctx, req); err == nil {
		t.Fatal("expected create outbox failure")
	}
	if _, err := s.Tasks().Get(ctx, "job"); !errors.Is(err, bt.ErrNotFound) {
		t.Fatalf("failed create left task: %v", err)
	}
	removeFailure()
	created, err := s.Tasks().Create(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	started, err := s.Tasks().Start(ctx, &bt.Revision{TaskID: "job", ExpectedVersion: created.Version})
	if err != nil {
		t.Fatal(err)
	}
	notification := &bt.Notice{EventID: "progress-1", Kind: "progress", Data: []byte("hello")}
	installFailure()
	if err = s.Tasks().EnqueueTaskNotification(ctx, "job", started.Attempt, notification); err == nil {
		t.Fatal("expected custom notification outbox failure")
	}
	var count int
	if err = s.DB().QueryRow("SELECT COUNT(*) FROM eino_notification_replays WHERE task_id=?", "job").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatal("failed notification retained replay metadata")
	}
	if _, err = s.Tasks().Complete(ctx, &bt.Completion{TaskID: "job", ExpectedVersion: started.Version, Data: []byte("done")}); err == nil {
		t.Fatal("expected terminal outbox failure")
	}
	got, err := s.Tasks().Get(ctx, "job")
	if err != nil {
		t.Fatal(err)
	}
	if got.Version != started.Version || got.Status != bt.StatusRunning {
		t.Fatalf("failed completion persisted: %+v", got)
	}
	removeFailure()
	if err = s.Tasks().EnqueueTaskNotification(ctx, "job", started.Attempt, notification); err != nil {
		t.Fatalf("retry after rollback: %v", err)
	}
	if _, err = s.Tasks().Complete(ctx, &bt.Completion{TaskID: "job", ExpectedVersion: started.Version, Data: []byte("done")}); err != nil {
		t.Fatal(err)
	}
}

func writeCrashSession(t *testing.T, ctx context.Context, s *Store) {
	t.Helper()
	service, err := sessiondb.New(s.DB())
	if err != nil {
		t.Fatal(err)
	}
	created, err := service.Create(ctx, &session.CreateRequest{AppName: "app", UserID: "user", SessionID: "session"})
	if err != nil {
		t.Fatal(err)
	}
	input := session.NewEvent(ctx, "run")
	input.Author = "user"
	input.Content = genai.NewContentFromText("survives crash", genai.RoleUser)
	if err = service.AppendEvent(ctx, created.Session, input); err != nil {
		t.Fatal(err)
	}
}

func checkCrashSession(t *testing.T, ctx context.Context, s *Store) {
	t.Helper()
	service, err := sessiondb.New(s.DB())
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := service.Get(ctx, &session.GetRequest{AppName: "app", UserID: "user", SessionID: "session"})
	if err != nil {
		t.Fatal(err)
	}
	events := loaded.Session.Events()
	if events.Len() != 1 || events.At(0).InvocationID != "run" || events.At(0).Content == nil || len(events.At(0).Content.Parts) != 1 || events.At(0).Content.Parts[0].Text != "survives crash" {
		t.Fatal("ADK session event lost on restart")
	}
}
