package automation

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
)

func fixture(t *testing.T, run Runner) *Scheduler {
	t.Helper()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	s, err := New(context.Background(), db.DB(), run)
	if err != nil {
		t.Fatal(err)
	}
	return s
}
func TestOccurrenceRunMigrationAndAdmission(t *testing.T) {
	ctx := t.Context()
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	db := store.DB()
	// The original table had only a shared session ID. Two such rows must
	// remain readable after the upgrade, without manufacturing a run ID.
	if _, err = db.ExecContext(ctx, `CREATE TABLE harness_schedule_occurrences(
id TEXT PRIMARY KEY,schedule_id TEXT NOT NULL,due_ms INTEGER NOT NULL,status TEXT NOT NULL,session_id TEXT NOT NULL DEFAULT '',text TEXT NOT NULL DEFAULT '',is_read INTEGER NOT NULL DEFAULT 0,UNIQUE(schedule_id,due_ms));
INSERT INTO harness_schedule_occurrences VALUES('a','s',1,'completed','shared','old answer',0),
 ('b','s',2,'needs_attention','shared','pending',0)`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		s, err := New(ctx, db, nil)
		if err != nil {
			t.Fatal(err)
		}
		history, err := s.History(ctx, "s")
		if err != nil || len(history) != 2 || history[0].Outcome.RunID != "" || history[1].Outcome.RunID != "" || history[1].Outcome.Text != "old answer" {
			t.Fatal(history, err)
		}
	}
	if _, err = db.ExecContext(ctx, `INSERT INTO harness_schedule_occurrences(id,schedule_id,due_ms,status,session_id)
VALUES('c','s',3,'running','shared'), ('d','s',4,'running','shared')`); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for range 2 {
		if err = BindOccurrenceRunTx(ctx, tx, "s", "c", "shared", "run"); err != nil {
			t.Fatal(err)
		}
	}
	for _, bad := range [][4]string{
		{"s", "b", "shared", "other"}, {"s", "c", "other", "run"}, {"s", "c", "shared", "other"},
		{"other", "c", "shared", "run"}, {"s", "d", "shared", "run"},
	} {
		if err := BindOccurrenceRunTx(ctx, tx, bad[0], bad[1], bad[2], bad[3]); err == nil {
			t.Fatalf("incorrect run ownership accepted: %v", bad)
		}
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM harness_schedule_occurrences WHERE run_id<>''`).Scan(&n); err != nil || n != 0 {
		t.Fatal("run binding survived rollback", n, err)
	}
}

func TestPruneKeepsOccurrenceWithOpenCheckpoint(t *testing.T) {
	ctx := t.Context()
	s := fixture(t, nil)
	now := time.Now()
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE harness_executions(session_id TEXT, run_id TEXT, status TEXT);
INSERT INTO harness_executions VALUES('shared','second','waiting_input');
INSERT INTO harness_schedules(id,spec,paused,next_ms) VALUES ('task','{"reuse_session":true}',0,0);
INSERT INTO harness_schedule_occurrences(id,schedule_id,due_ms,status,session_id,run_id) VALUES
 ('reused','task',0,'completed','shared','initial'),
 ('older','task',1,'needs_attention','shared','first'),
 ('waiting','task',2,'needs_attention','shared','second');
INSERT INTO harness_schedule_occurrences(id,schedule_id,due_ms,status)
VALUES('latest','task',?,'skipped')`, now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := s.Prune(ctx, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetOccurrence(ctx, "waiting"); err != nil {
		t.Fatal("active checkpoint lost after skips", err)
	}
	if _, err := s.GetOccurrence(ctx, "reused"); err != nil {
		t.Fatal("last reusable session lost after skips", err)
	}
	if _, err := s.GetOccurrence(ctx, "older"); !errors.Is(err, ErrNotFound) {
		t.Fatal("unrelated expired occurrence retained", err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE harness_executions SET status='completed';
UPDATE harness_schedules SET spec='{}'`); err != nil {
		t.Fatal(err)
	}
	if err := s.Prune(ctx, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetOccurrence(ctx, "waiting"); !errors.Is(err, ErrNotFound) {
		t.Fatal("expired resolved occurrence retained", err)
	}
	if _, err := s.GetOccurrence(ctx, "reused"); !errors.Is(err, ErrNotFound) {
		t.Fatal("reuse disabled but expired occurrence retained", err)
	}
}

func TestScheduleCalendarTimezonesAndValidation(t *testing.T) {
	now := time.Date(2026, 10, 17, 0, 0, 0, 0, time.UTC)
	next, err := (Spec{Kind: "cron", Cron: "0 9 * * *", Timezone: "Asia/Shanghai"}).Next(now)
	if err != nil || !next.Equal(now.Add(time.Hour)) {
		t.Fatal(next, err)
	}
	next, err = (Spec{Kind: "cron", Cron: "30 2 * * *", Timezone: "America/New_York"}).Next(time.Date(2026, 3, 8, 6, 0, 0, 0, time.UTC))
	if err != nil || next.Day() != 9 {
		t.Fatalf("DST gap: %v %v", next, err)
	}
	for _, spec := range []Spec{{Kind: "interval", EverySeconds: 1}, {Kind: "cron", Cron: "@every 1s"}, {Kind: "cron", Cron: "TZ=UTC * * * * *"}, {Kind: "once"}, {Kind: "cron", Cron: "0 9 * * *", Timezone: "invalid"}} {
		if _, err := spec.Next(now); err == nil {
			t.Fatal("invalid spec accepted", spec)
		}
	}
}
func TestScheduleDurableClaimCoalescingNotificationsAndPause(t *testing.T) {
	calls := 0
	s := fixture(t, func(_ context.Context, _ Spec, bind func(string) error) (Outcome, error) {
		calls++
		if err := bind("session-one"); err != nil {
			return Outcome{}, err
		}
		return Outcome{Status: "completed", SessionID: "session-one", Text: "result"}, nil
	})
	ctx := context.Background()
	schedule, err := s.Create(ctx, Spec{Name: "daily", Workspace: t.TempDir(), Prompt: "Read report", Kind: "interval", EverySeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	// Within the default one-hour misfire grace, many missed intervals
	// coalesce into one run.
	now := time.Now().Add(50 * time.Minute)
	if err = s.Tick(ctx, now); err != nil {
		t.Fatal(err)
	}
	if err = s.Tick(ctx, now); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatal("missed occurrences replayed", calls)
	}
	history, err := s.History(ctx, schedule.Spec.ID)
	if err != nil || len(history) != 1 || history[0].Outcome.Status != "completed" || history[0].Read {
		t.Fatal(history, err)
	}
	if err = s.Acknowledge(ctx, history[0].ID); err != nil {
		t.Fatal(err)
	}
	if err = s.SetPaused(ctx, schedule.Spec.ID, true, currentRevision(t, s, schedule.Spec.ID)); err != nil {
		t.Fatal(err)
	}
	if err = s.Tick(ctx, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatal("paused schedule ran")
	}
	if err = s.SetPaused(ctx, schedule.Spec.ID, false, currentRevision(t, s, schedule.Spec.ID)); err != nil {
		t.Fatal(err)
	}
}
func TestScheduleRestartDoesNotReplayUncertainEffects(t *testing.T) {
	s := fixture(t, func(context.Context, Spec, func(string) error) (Outcome, error) {
		t.Fatal("uncertain occurrence replayed")
		return Outcome{}, nil
	})
	ctx := context.Background()
	v, err := s.Create(ctx, Spec{Name: "once", Workspace: t.TempDir(), Prompt: "Task", Kind: "once", At: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.db.Exec(`INSERT INTO harness_schedule_occurrences(id,schedule_id,due_ms,status) VALUES('crashed',?,1,'running')`, v.Spec.ID)
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := New(ctx, s.db, s.run)
	if err != nil {
		t.Fatal(err)
	}
	if err = reopened.Tick(ctx, time.Now().Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	h, err := reopened.History(ctx, v.Spec.ID)
	if err != nil || h[0].Outcome.Status != "unknown" {
		t.Fatal(h, err)
	}
}
func TestScheduleFailurePausesRecurrenceAfterThreshold(t *testing.T) {
	fail := true
	s := fixture(t, func(context.Context, Spec, func(string) error) (Outcome, error) {
		if fail {
			return Outcome{SessionID: "failed"}, errors.New("needs permission")
		}
		return Outcome{Status: "completed"}, nil
	})
	ctx := context.Background()
	v, err := s.Create(ctx, Spec{Name: "task", Workspace: t.TempDir(), Prompt: "Task", Kind: "interval", EverySeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	tickNext := func() {
		t.Helper()
		now = currentSchedule(t, s, v.Spec.ID).Next
		if err := s.Tick(ctx, now); err != nil {
			t.Fatal(err)
		}
	}
	tickNext()
	tickNext()
	if got := currentSchedule(t, s, v.Spec.ID); got.Paused || got.Failures != 2 {
		t.Fatal("recurring task paused before threshold", got)
	}
	// A success resets the streak.
	fail = false
	tickNext()
	fail = true
	if got := currentSchedule(t, s, v.Spec.ID); got.Paused || got.Failures != 0 {
		t.Fatal("success did not reset failures", got)
	}
	for range DefaultPauseAfterFailures {
		tickNext()
	}
	got := currentSchedule(t, s, v.Spec.ID)
	if !got.Paused || got.PauseReason != "needs_attention" || got.Failures != DefaultPauseAfterFailures {
		t.Fatal(got)
	}
	h, err := s.History(ctx, v.Spec.ID)
	if err != nil || h[0].Outcome.Status != "needs_attention" {
		t.Fatal(h, err)
	}
	strict, err := s.Create(ctx, Spec{Name: "strict", Workspace: t.TempDir(), Prompt: "Task", Kind: "interval", EverySeconds: 60, PauseAfterFailures: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Tick(ctx, strict.Next); err != nil {
		t.Fatal(err)
	}
	if got := currentSchedule(t, s, strict.Spec.ID); !got.Paused || got.PauseReason != "needs_attention" {
		t.Fatal("pause_after_failures=1 did not pause", got)
	}
}

func TestScheduleNotificationFailureKeepsReceiptAndStopsReplay(t *testing.T) {
	ctx := context.Background()
	calls := 0
	s := fixture(t, func(context.Context, Spec, func(string) error) (Outcome, error) {
		calls++
		return Outcome{Status: "completed", Text: "done"}, nil
	})
	v, err := s.Create(ctx, Spec{Name: "once", Workspace: t.TempDir(), Prompt: "task", Kind: "once", At: time.Now().Add(time.Minute), NotifyWeChat: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	if v.Spec.NotifyWeChat != "" || v.Spec.Notify == nil || v.Spec.Notify.Channel != "wechat" || v.Spec.Notify.Sender != "alice" {
		t.Fatal("legacy target not upgraded", v.Spec)
	}
	s.NotifyTx = func(ctx context.Context, tx *sql.Tx, _ Spec, occ Occurrence) error {
		// A partial outbox write must be rolled back with the failure.
		if _, err := tx.ExecContext(ctx, `UPDATE harness_schedule_occurrences SET text='corrupted' WHERE id=?`, occ.ID); err != nil {
			return err
		}
		return errors.New("outbox unavailable")
	}
	if err = s.Tick(ctx, time.Now().Add(2*time.Minute)); err == nil {
		t.Fatal("lost notification failure")
	}
	got := currentSchedule(t, s, v.Spec.ID)
	if got.Active {
		t.Fatal("notification failure stranded a running occurrence", got)
	}
	s, err = New(ctx, s.db, s.run)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Tick(ctx, time.Now().Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatal("effect replayed")
	}
	if err = s.Delete(ctx, v.Spec.ID, currentRevision(t, s, v.Spec.ID)); err != nil {
		t.Fatal(err)
	}
	h, err := s.History(ctx, v.Spec.ID)
	if err != nil || len(h) != 1 || h[0].Outcome.Status != "completed" || h[0].Outcome.Text != "done" || h[0].Notification != "enqueue_failed" {
		t.Fatal(h, err)
	}
}

func TestScheduleOnceSubmillisecondDueDoesNotRunTwice(t *testing.T) {
	calls := 0
	s := fixture(t, func(context.Context, Spec, func(string) error) (Outcome, error) {
		calls++
		return Outcome{Status: "completed"}, nil
	})
	ctx := context.Background()
	at := time.Now().Add(time.Minute).Truncate(time.Millisecond).Add(500 * time.Microsecond)
	_, err := s.Create(ctx, Spec{Name: "precise", Workspace: t.TempDir(), Prompt: "task", Kind: "once", At: at})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Tick(ctx, at.Truncate(time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if err = s.Tick(ctx, at.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatal("once ran twice", calls)
	}
}

func TestScheduleCloseCancelsAndJoinsActiveDispatch(t *testing.T) {
	started, stopped := make(chan struct{}), make(chan struct{})
	s := fixture(t, func(ctx context.Context, _ Spec, bind func(string) error) (Outcome, error) {
		if err := bind("cancelled-session"); err != nil {
			return Outcome{}, err
		}
		close(started)
		<-ctx.Done()
		close(stopped)
		return Outcome{SessionID: "cancelled-session"}, ctx.Err()
	})
	ctx := context.Background()
	v, err := s.Create(ctx, Spec{Name: "shutdown", Workspace: t.TempDir(), Prompt: "Task", Kind: "interval", EverySeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.ExecContext(ctx, `UPDATE harness_schedules SET next_ms=? WHERE id=?`, time.Now().UnixMilli(), v.Spec.ID); err != nil {
		t.Fatal(err)
	}
	s.Start(ctx)
	t.Cleanup(s.Close)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("dispatch did not start")
	}
	closed := make(chan struct{})
	go func() { s.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("scheduler close did not join dispatch")
	}
	select {
	case <-stopped:
	default:
		t.Fatal("close returned before dispatch stopped")
	}
	history, err := s.History(ctx, v.Spec.ID)
	if err != nil || len(history) != 1 || history[0].Outcome.Status != "needs_attention" || history[0].Outcome.SessionID != "cancelled-session" {
		t.Fatal("shutdown lost terminal persistence", history, err)
	}
}

func TestScheduleLiveProgressCancelAndUnreadCount(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var mode string
	s := fixture(t, func(ctx context.Context, _ Spec, bind func(string) error) (Outcome, error) {
		if err := bind("live-session"); err != nil {
			return Outcome{}, err
		}
		ReportProgress(ctx, LiveProgress{ToolCalls: 2, Phase: "tool", CurrentTool: "bash"})
		if mode == "cancel" {
			close(started)
			<-ctx.Done()
			return Outcome{SessionID: "live-session"}, ctx.Err()
		}
		close(release)
		return Outcome{Status: "completed", SessionID: "live-session", Text: "all green"}, nil
	})
	ctx := context.Background()
	v, err := s.Create(ctx, Spec{Name: "live-check", Workspace: t.TempDir(), Prompt: "Inspect", Kind: "interval", EverySeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	mode = "cancel"
	if _, err = s.db.ExecContext(ctx, `UPDATE harness_schedules SET next_ms=? WHERE id=?`, time.Now().UnixMilli(), v.Spec.ID); err != nil {
		t.Fatal(err)
	}
	s.Start(ctx)
	t.Cleanup(s.Close)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("dispatch did not start")
	}
	live, err := s.Get(ctx, v.Spec.ID)
	if err != nil || live.Last == nil || live.Last.Outcome.Status != "running" ||
		live.Last.ProgressPhase != "tool" || live.Last.CurrentTool != "bash" ||
		live.Last.Outcome.ToolCalls != 2 || live.Last.StartedMS == 0 {
		t.Fatalf("unexpected live progress overlay: %+v %v", live.Last, err)
	}
	occ, err := s.GetOccurrence(ctx, live.Last.ID)
	if err != nil || occ.ProgressPhase != "tool" || occ.CurrentTool != "bash" || occ.Outcome.ToolCalls != 2 {
		t.Fatalf("GetOccurrence missing live progress: %+v %v", occ, err)
	}
	cancelled, err := s.CancelRunning(ctx, v.Spec.ID)
	if err != nil || !cancelled {
		t.Fatalf("CancelRunning failed: %v %v", cancelled, err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		got, err := s.GetOccurrence(ctx, live.Last.ID)
		if err == nil && got.Outcome.Status == "cancelled" {
			occ = got
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if occ.Outcome.Status != "cancelled" || occ.Outcome.AttentionReason != "cancelled" || occ.FinishedMS == 0 {
		t.Fatalf("expected cancelled terminal occurrence: %+v", occ)
	}
	after, err := s.Get(ctx, v.Spec.ID)
	if err != nil || after.Paused || after.Failures != 0 {
		t.Fatalf("user cancel must not increment failures or pause schedule: %+v %v", after, err)
	}
	unread, err := s.UnreadCount(ctx)
	if err != nil || unread != 1 {
		t.Fatalf("expected 1 unread occurrence, got %d (%v)", unread, err)
	}
	if err = s.Acknowledge(ctx, occ.ID); err != nil {
		t.Fatal(err)
	}
	if unread, err = s.UnreadCount(ctx); err != nil || unread != 0 {
		t.Fatalf("expected 0 unread after ack, got %d (%v)", unread, err)
	}
}

func TestScheduleTriageInboxResumeAndRecentForBot(t *testing.T) {
	runNum := 0
	var notified []Occurrence
	s := fixture(t, func(ctx context.Context, _ Spec, bind func(string) error) (Outcome, error) {
		runNum++
		if err := bind(fmt.Sprintf("run-sess-%d", runNum)); err != nil {
			return Outcome{}, err
		}
		switch runNum {
		case 1:
			return Outcome{Status: "completed", SessionID: "run-sess-1", Text: "same summary"}, nil
		case 2:
			return Outcome{Status: "completed", SessionID: "run-sess-2", Text: "same summary"}, nil
		default:
			return Outcome{Status: "needs_attention", SessionID: "run-sess-3", Text: "waiting for approval", AttentionReason: "permission_required:write_file"}, nil
		}
	})
	s.NotifyTx = func(_ context.Context, _ *sql.Tx, _ Spec, occ Occurrence) error {
		notified = append(notified, occ)
		return nil
	}
	ctx := context.Background()
	ws := t.TempDir()
	// Task A uses notify.when="changed" + bot_current so duplicate completed results auto-archive.
	a, err := s.Create(ctx, Spec{
		Name: "changed-bot", Workspace: ws, Prompt: "check", Kind: "interval", EverySeconds: 60,
		Notify: &NotificationTarget{Channel: "desktop", Account: "local", Conversation: "bot_current", Sender: "desktop", When: "changed"},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Run 1: unread (first completed result)
	if err = s.Tick(ctx, a.Next); err != nil {
		t.Fatal(err)
	}
	// Run 2: same text -> suppressed -> auto_archived!
	a, err = s.Get(ctx, a.Spec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Tick(ctx, a.Next); err != nil {
		t.Fatal(err)
	}
	// Task B fails with needs_attention (PauseAfterFailures=1 pauses it).
	b, err := s.Create(ctx, Spec{
		Name: "needs-approval", Workspace: t.TempDir(), Prompt: "write", Kind: "interval", EverySeconds: 60,
		PauseAfterFailures: 1,
		Notify:             &NotificationTarget{Channel: "desktop", Account: "local", Conversation: "bot_current", Sender: "desktop"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Tick(ctx, b.Next); err != nil {
		t.Fatal(err)
	}

	items, counts, err := s.Inbox(ctx, 50)
	if err != nil {
		t.Fatal(err)
	}
	if counts["needs_attention"] != 1 || counts["unread"] != 1 || counts["auto_archived"] != 1 {
		t.Fatalf("unexpected inbox counts: %+v", counts)
	}
	if len(items) != 3 || items[0].TriageState != "needs_attention" || items[1].TriageState != "unread" || items[2].TriageState != "auto_archived" {
		t.Fatalf("unexpected inbox ordering: %+v", items)
	}
	if items[0].ScheduleName != "needs-approval" {
		t.Fatalf("expected schedule_name populated: %+v", items[0])
	}

	// archive_all_unread archives unread completed items but leaves needs_attention intact.
	updated, err := s.SetTriage(ctx, nil, "archive_all_unread")
	if err != nil || updated != 1 {
		t.Fatalf("archive_all_unread updated=%d err=%v", updated, err)
	}
	unread, err := s.UnreadCount(ctx)
	if err != nil || unread != 1 {
		t.Fatalf("expected needs_attention to remain counted in UnreadCount=1, got %d (%v)", unread, err)
	}
	// Restore archived item to unread.
	if updated, err = s.SetTriage(ctx, []string{items[1].ID}, "unread"); err != nil || updated != 1 {
		t.Fatalf("SetTriage unread failed: %d %v", updated, err)
	}

	// RecentForBot returns bot_current non-suppressed occurrences (excludes auto_archived suppressed run 2).
	recent, err := s.RecentForBot(ctx, nil, time.Now().Add(-time.Hour), 5)
	if err != nil || len(recent) != 2 {
		t.Fatalf("expected 2 non-suppressed bot occurrences, got %d (%v)", len(recent), err)
	}

	// ResumeOccurrence resumes the needs_attention occurrence to completed and unpauses the schedule.
	attID := items[0].ID
	if err = s.ResumeOccurrence(ctx, attID, func(_ context.Context, _ Spec, occ Occurrence) (Outcome, error) {
		return Outcome{Status: "completed", SessionID: occ.Outcome.SessionID, Text: "approved and finished"}, nil
	}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	var resumed Occurrence
	for time.Now().Before(deadline) {
		resumed, err = s.GetOccurrence(ctx, attID)
		if err == nil && resumed.Outcome.Status == "completed" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if resumed.Outcome.Status != "completed" || resumed.TriageState != "unread" || resumed.Outcome.Text != "approved and finished" {
		t.Fatalf("unexpected resumed occurrence: %+v", resumed)
	}
	bAfter, err := s.Get(ctx, b.Spec.ID)
	if err != nil || bAfter.Paused || bAfter.Failures != 0 {
		t.Fatalf("expected resumed completion to clear failures and unpause needs_attention schedule: %+v %v", bAfter, err)
	}
	if len(notified) < 3 || notified[len(notified)-1].ID != attID || notified[len(notified)-1].Outcome.Status != "completed" {
		t.Fatalf("expected NotifyTx on resumed completion: %+v", notified)
	}
}

func TestScheduleEventWakeAndLifecycleHooks(t *testing.T) {
	ctx := context.Background()
	startedCh := make(chan struct{}, 1)
	var mu sync.Mutex
	var kinds []string
	var finishedEvent ScheduleEvent
	s := fixture(t, func(runCtx context.Context, _ Spec, bind func(string) error) (Outcome, error) {
		if OccurrenceID(runCtx) == "" {
			t.Error("expected OccurrenceID in runCtx")
		}
		if err := bind("wake-session"); err != nil {
			return Outcome{}, err
		}
		select {
		case startedCh <- struct{}{}:
		default:
		}
		ReportProgress(runCtx, LiveProgress{ToolCalls: 1, Phase: "tool", CurrentTool: "bash"})
		return Outcome{Status: "completed", SessionID: "wake-session", Text: "fast wake"}, nil
	})
	s.NotifyTx = func(_ context.Context, _ *sql.Tx, _ Spec, _ Occurrence) error { return nil }
	s.OnEvent = func(ev ScheduleEvent) {
		mu.Lock()
		kinds = append(kinds, ev.Kind)
		if ev.Kind == "occurrence_finished" {
			finishedEvent = ev
		}
		mu.Unlock()
	}
	v, err := s.Create(ctx, Spec{
		Name: "fast-wake", Workspace: t.TempDir(), Prompt: "ping",
		Kind: "interval", EverySeconds: 3600,
		Notify: &NotificationTarget{Channel: "desktop", Account: "local", Conversation: "bot_current", Sender: "desktop"},
	})
	if err != nil {
		t.Fatal(err)
	}
	s.Start(ctx)
	t.Cleanup(s.Close)

	// Wait briefly so the scheduler is parked on its long Next-Due timer.
	time.Sleep(50 * time.Millisecond)
	before := time.Now()
	if _, err = s.RunNow(ctx, v.Spec.ID, v.Revision); err != nil {
		t.Fatal(err)
	}
	select {
	case <-startedCh:
		if elapsed := time.Since(before); elapsed > 700*time.Millisecond {
			t.Fatalf("expected event-driven wake well below 1s ticker, took %v", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RunNow did not wake scheduler")
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		done := finishedEvent.Kind == "occurrence_finished"
		mu.Unlock()
		if done {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	hasKind := func(want string) bool {
		for _, k := range kinds {
			if k == want {
				return true
			}
		}
		return false
	}
	for _, want := range []string{"schedule_changed", "occurrence_started", "occurrence_progress", "occurrence_finished"} {
		if !hasKind(want) {
			t.Fatalf("missing lifecycle event %q in %v", want, kinds)
		}
	}
	if !finishedEvent.DesktopDeliveryReady || finishedEvent.Status != "completed" {
		t.Fatalf("unexpected finishedEvent: %+v", finishedEvent)
	}
}
