package automation

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func mustCreate(t *testing.T, s *Scheduler, spec Spec) Schedule {
	t.Helper()
	if spec.Workspace == "" {
		spec.Workspace = t.TempDir()
	}
	if spec.Prompt == "" {
		spec.Prompt = "task"
	}
	v, err := s.Create(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestScheduleLoopSurvivesInvalidSpecAndKeepsRunningOthers(t *testing.T) {
	ran := make(chan string, 4)
	s := fixture(t, func(_ context.Context, spec Spec, _ func(string) error) (Outcome, error) {
		ran <- spec.Name
		return Outcome{Status: "completed"}, nil
	})
	ctx := context.Background()
	broken := mustCreate(t, s, Spec{Name: "broken", Kind: "interval", EverySeconds: 60})
	healthy := mustCreate(t, s, Spec{Name: "healthy", Kind: "interval", EverySeconds: 60})
	now := time.Now().UnixMilli()
	if _, err := s.db.ExecContext(ctx, `UPDATE harness_schedules SET spec='not json',next_ms=? WHERE id=?`, now-1000, broken.Spec.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE harness_schedules SET next_ms=? WHERE id=?`, now, healthy.Spec.ID); err != nil {
		t.Fatal(err)
	}
	s.Start(ctx)
	t.Cleanup(s.Close)
	select {
	case name := <-ran:
		if name != "healthy" {
			t.Fatal(name)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("invalid task blocked the calendar")
	}
	var paused bool
	var reason string
	if err := s.db.QueryRowContext(ctx, `SELECT paused,pause_reason FROM harness_schedules WHERE id=?`, broken.Spec.ID).Scan(&paused, &reason); err != nil || !paused || reason != "invalid_spec" {
		t.Fatal(paused, reason, err)
	}
	status := s.Status().(map[string]any)
	if status["running"] != true || !strings.Contains(status["error"].(string), broken.Spec.ID) {
		t.Fatal("loop stopped or quarantine not reported", status)
	}
}

func TestScheduleLongRunDoesNotDelayOtherDueTasks(t *testing.T) {
	release := make(chan struct{})
	fastDone := make(chan struct{})
	s := fixture(t, func(_ context.Context, spec Spec, _ func(string) error) (Outcome, error) {
		if spec.Name == "slow" {
			select {
			case <-fastDone:
			case <-time.After(5 * time.Second):
				return Outcome{}, errors.New("fast task waited behind slow task")
			}
			<-release
		} else {
			close(fastDone)
		}
		return Outcome{Status: "completed"}, nil
	})
	ctx := context.Background()
	slow := mustCreate(t, s, Spec{Name: "slow", Kind: "interval", EverySeconds: 60})
	fast := mustCreate(t, s, Spec{Name: "fast", Kind: "interval", EverySeconds: 60})
	due := time.Now().UnixMilli()
	// The slow task is claimed first.
	if _, err := s.db.ExecContext(ctx, `UPDATE harness_schedules SET next_ms=CASE id WHEN ? THEN ? ELSE ? END`, slow.Spec.ID, due-1, due); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.Tick(ctx, time.UnixMilli(due)) }()
	select {
	case <-fastDone:
	case <-time.After(5 * time.Second):
		t.Fatal("fast task did not run while slow task was active")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{slow.Spec.ID, fast.Spec.ID} {
		if got := currentSchedule(t, s, id); got.Last == nil || got.Last.Outcome.Status != "completed" {
			t.Fatal(got)
		}
	}
}

func TestScheduleActiveTaskIsNotClaimedTwice(t *testing.T) {
	var calls atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	s := fixture(t, func(context.Context, Spec, func(string) error) (Outcome, error) {
		if calls.Add(1) == 1 {
			close(entered)
			<-release
		}
		return Outcome{Status: "completed"}, nil
	})
	ctx := context.Background()
	v := mustCreate(t, s, Spec{Name: "overlap", Kind: "interval", EverySeconds: 60})
	done := make(chan error, 1)
	go func() { done <- s.Tick(ctx, v.Next) }()
	<-entered
	// The next interval falls due while the first occurrence still runs.
	if err := s.Tick(ctx, v.Next.Add(90*time.Second)); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatal("overlapping occurrence started", calls.Load())
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// Once finished, the overdue occurrence runs once (coalesced).
	if err := s.Tick(ctx, v.Next.Add(90*time.Second)); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatal(calls.Load())
	}
}

func TestScheduleRestartKeepsRecurringCalendarButCountsFailure(t *testing.T) {
	ctx := context.Background()
	s := fixture(t, nil)
	recurring := mustCreate(t, s, Spec{Name: "daily", Kind: "cron", Cron: "0 9 * * *", Timezone: "UTC"})
	once := mustCreate(t, s, Spec{Name: "once", Kind: "once", At: time.Now().Add(time.Hour)})
	for _, id := range []string{recurring.Spec.ID, once.Spec.ID} {
		if _, err := s.db.Exec(`INSERT INTO harness_schedule_occurrences(id,schedule_id,due_ms,status) VALUES(?,?,1,'running')`, "crash-"+id, id); err != nil {
			t.Fatal(err)
		}
	}
	reopened, err := New(ctx, s.db, s.run)
	if err != nil {
		t.Fatal(err)
	}
	got := currentSchedule(t, reopened, recurring.Spec.ID)
	if got.Paused || got.Failures != 1 || got.Active || got.Last.Outcome.Status != "unknown" {
		t.Fatal("restart paused a recurring task", got)
	}
	if got = currentSchedule(t, reopened, once.Spec.ID); !got.Paused || got.PauseReason != "interrupted" {
		t.Fatal("restart did not fence one-time task", got)
	}
}

func TestScheduleMisfireGraceSkipsStaleOccurrences(t *testing.T) {
	ctx := context.Background()
	var calls atomic.Int32
	s := fixture(t, func(context.Context, Spec, func(string) error) (Outcome, error) {
		calls.Add(1)
		return Outcome{Status: "completed"}, nil
	})
	daily := mustCreate(t, s, Spec{Name: "daily", Kind: "cron", Cron: "0 9 * * *", Timezone: "UTC"})
	late := daily.Next.Add(3 * time.Hour)
	if err := s.Tick(ctx, late); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 0 {
		t.Fatal("stale occurrence ran")
	}
	got := currentSchedule(t, s, daily.Spec.ID)
	if got.Paused || !got.Next.After(late) || got.Last.Outcome.Status != "skipped" || got.Failures != 0 {
		t.Fatal(got)
	}
	never := mustCreate(t, s, Spec{Name: "never skip", Kind: "cron", Cron: "0 9 * * *", Timezone: "UTC", MisfireGraceSeconds: -1})
	if err := s.Tick(ctx, never.Next.Add(72*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatal("misfire_grace_seconds=-1 skipped", calls.Load())
	}
	for _, bad := range []int64{-2, 31536001} {
		if _, err := s.Create(ctx, Spec{Name: "bad", Workspace: t.TempDir(), Prompt: "x", Kind: "interval", EverySeconds: 60, MisfireGraceSeconds: bad}); !errors.Is(err, ErrInvalid) {
			t.Fatal(bad, err)
		}
	}
}

func TestScheduleIntervalStaysOnItsGrid(t *testing.T) {
	ctx := context.Background()
	s := fixture(t, func(context.Context, Spec, func(string) error) (Outcome, error) {
		return Outcome{Status: "completed"}, nil
	})
	v := mustCreate(t, s, Spec{Name: "grid", Kind: "interval", EverySeconds: 600})
	v = currentSchedule(t, s, v.Spec.ID) // persisted millisecond precision
	if err := s.Tick(ctx, v.Next.Add(7*time.Second)); err != nil {
		t.Fatal(err)
	}
	if got := currentSchedule(t, s, v.Spec.ID).Next; !got.Equal(v.Next.Add(600 * time.Second)) {
		t.Fatal("dispatch latency drifted the interval", got, v.Next)
	}
	// Several missed slots coalesce onto the next slot of the same grid.
	if err := s.Tick(ctx, v.Next.Add(35*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := currentSchedule(t, s, v.Spec.ID).Next; !got.Equal(v.Next.Add(40 * time.Minute)) {
		t.Fatal(got, v.Next)
	}
}

func TestScheduleNotifyWhenFiltersOutcomes(t *testing.T) {
	ctx := context.Background()
	result := Outcome{Status: "completed", Text: "same"}
	s := fixture(t, func(context.Context, Spec, func(string) error) (Outcome, error) { return result, nil })
	var sent []string
	s.NotifyTx = func(_ context.Context, _ *sql.Tx, spec Spec, occ Occurrence) error {
		if spec.NotifyWeChat != "" || spec.Notify == nil {
			t.Fatal("outbox received a legacy target", spec)
		}
		sent = append(sent, spec.Notify.When+":"+occ.Outcome.Status+":"+occ.Outcome.Text)
		return nil
	}
	target := func(when string) *NotificationTarget {
		return &NotificationTarget{Channel: "feishu", Account: "bot", Conversation: "chat", Sender: "alice", When: when}
	}
	changed := mustCreate(t, s, Spec{Name: "changed", Kind: "interval", EverySeconds: 60, Notify: target("changed")})
	failure := mustCreate(t, s, Spec{Name: "failure", Kind: "interval", EverySeconds: 60, Notify: target("failure")})
	base := time.Now().UnixMilli()
	tick := func() {
		t.Helper()
		base += 1000
		now := base
		if _, err := s.db.ExecContext(ctx, `UPDATE harness_schedules SET next_ms=?`, now); err != nil {
			t.Fatal(err)
		}
		if err := s.Tick(ctx, time.UnixMilli(now)); err != nil {
			t.Fatal(err)
		}
	}
	tick() // first result is always new
	tick() // same result: changed suppresses
	result = Outcome{Status: "completed", Text: "different"}
	tick()
	result = Outcome{Status: "needs_attention", Text: "broken"}
	tick()
	want := []string{"changed:completed:same", "changed:completed:different", "changed:needs_attention:broken", "failure:needs_attention:broken"}
	if len(sent) != len(want) {
		t.Fatal(sent)
	}
	for _, w := range want {
		found := false
		for _, got := range sent {
			found = found || got == w
		}
		if !found {
			t.Fatal("missing", w, sent)
		}
	}
	for _, id := range []string{changed.Spec.ID, failure.Spec.ID} {
		h, err := s.History(ctx, id)
		if err != nil || len(h) != 4 {
			t.Fatal(h, err)
		}
		suppressed := 0
		for _, o := range h {
			if o.Notification == "suppressed" {
				suppressed++
			}
		}
		if (id == changed.Spec.ID && suppressed != 1) || (id == failure.Spec.ID && suppressed != 3) {
			t.Fatal(id, h)
		}
	}
	if _, err := s.Create(ctx, Spec{Name: "bad", Workspace: t.TempDir(), Prompt: "x", Kind: "interval", EverySeconds: 60, Notify: target("sometimes")}); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
}

func TestScheduleRunNowLeavesCalendarPauseAndStreak(t *testing.T) {
	ctx := context.Background()
	var calls atomic.Int32
	triggers := make(chan string, 4)
	s := fixture(t, func(context.Context, Spec, func(string) error) (Outcome, error) {
		calls.Add(1)
		return Outcome{Status: "needs_attention"}, nil
	})
	s.NotifyTx = func(_ context.Context, _ *sql.Tx, _ Spec, occ Occurrence) error {
		triggers <- occ.Trigger
		return nil
	}
	v := mustCreate(t, s, Spec{Name: "manual", Kind: "cron", Cron: "0 9 * * *", Timezone: "UTC", Notify: &NotificationTarget{Channel: "feishu", Account: "bot", Conversation: "chat", Sender: "alice"}})
	if err := s.SetPaused(ctx, v.Spec.ID, true, v.Revision); err != nil {
		t.Fatal(err)
	}
	paused := currentSchedule(t, s, v.Spec.ID)
	if _, err := s.RunNow(ctx, v.Spec.ID, v.Revision); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	requested, err := s.RunNow(ctx, v.Spec.ID, paused.Revision)
	if err != nil || !requested.RunRequested {
		t.Fatal(requested, err)
	}
	if err = s.Tick(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	got := currentSchedule(t, s, v.Spec.ID)
	if calls.Load() != 1 || !got.Paused || got.PauseReason != "manual" || got.Failures != 0 || got.RunRequested || !got.Next.Equal(paused.Next) || got.Last.Trigger != "manual" {
		t.Fatal(calls.Load(), got)
	}
	if trigger := <-triggers; trigger != "manual" {
		t.Fatal(trigger)
	}
	if err = s.Tick(ctx, time.Now()); err != nil || calls.Load() != 1 {
		t.Fatal("manual request replayed", calls.Load(), err)
	}
}

func TestScheduleUpdateEditsContentButNotTiming(t *testing.T) {
	ctx := context.Background()
	s := fixture(t, nil)
	v := mustCreate(t, s, Spec{Name: "old", Prompt: "old prompt", Kind: "cron", Cron: "0 9 * * *", Timezone: "UTC", Approval: "read_only"})
	name, prompt, reuse, failures := "new", "new prompt", true, 5
	if _, err := s.Update(ctx, v.Spec.ID, v.Revision, Patch{}); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	when := "failure"
	if _, err := s.Update(ctx, v.Spec.ID, v.Revision, Patch{NotifyWhen: &when}); !errors.Is(err, ErrInvalid) {
		t.Fatal("notify_when accepted without target", err)
	}
	got, err := s.Update(ctx, v.Spec.ID, v.Revision, Patch{Name: &name, Prompt: &prompt, ReuseSession: &reuse, PauseAfterFailures: &failures})
	if err != nil || got.Revision != v.Revision+1 || got.Spec.Name != name || got.Spec.Prompt != prompt || !got.Spec.ReuseSession || got.Spec.PauseAfterFailures != 5 {
		t.Fatal(got, err)
	}
	if got.Spec.ID != v.Spec.ID || got.Spec.Cron != v.Spec.Cron || got.Spec.Approval != "read_only" || got.Spec.Workspace != v.Spec.Workspace || !got.Next.Equal(v.Next) {
		t.Fatal("update changed identity, timing or permissions", got)
	}
	if _, err = s.Update(ctx, v.Spec.ID, v.Revision, Patch{Name: &name}); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	empty := " "
	if _, err = s.Update(ctx, v.Spec.ID, got.Revision, Patch{Prompt: &empty}); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
}

func TestScheduleReuseSessionPassesLatestCompletedSession(t *testing.T) {
	ctx := context.Background()
	var seen []string
	n := 0
	s := fixture(t, func(ctx context.Context, _ Spec, _ func(string) error) (Outcome, error) {
		seen = append(seen, PreviousSession(ctx))
		n++
		if n == 2 {
			return Outcome{Status: "needs_attention", SessionID: "failed"}, nil
		}
		return Outcome{Status: "completed", SessionID: "session-" + string(rune('0'+n))}, nil
	})
	v := mustCreate(t, s, Spec{Name: "reuse", Kind: "interval", EverySeconds: 60, ReuseSession: true})
	next := v.Next
	for range 3 {
		if err := s.Tick(ctx, next); err != nil {
			t.Fatal(err)
		}
		next = currentSchedule(t, s, v.Spec.ID).Next
	}
	if strings.Join(seen, ",") != ",session-1,session-1" {
		t.Fatal(seen)
	}
}

func TestSchedulePruneBoundsHistoryAndTombstones(t *testing.T) {
	ctx := context.Background()
	s := fixture(t, nil)
	kept := mustCreate(t, s, Spec{Name: "kept", Kind: "interval", EverySeconds: 60})
	gone := mustCreate(t, s, Spec{Name: "gone", Kind: "interval", EverySeconds: 60})
	now := time.Now()
	old := now.Add(-100 * 24 * time.Hour).UnixMilli()
	for i := range 120 {
		if _, err := s.db.Exec(`INSERT INTO harness_schedule_occurrences(id,schedule_id,due_ms,status) VALUES(?,?,?,'completed')`, "k"+string(rune(1000+i)), kept.Spec.ID, now.UnixMilli()-int64(i)*1000); err != nil {
			t.Fatal(err)
		}
	}
	for _, row := range []struct {
		id, schedule, status string
		due                  int64
	}{{"oldest-kept", kept.Spec.ID, "completed", old - 1}, {"orphan", gone.Spec.ID, "completed", old}, {"orphan-running", gone.Spec.ID, "running", old - 2}} {
		if _, err := s.db.Exec(`INSERT INTO harness_schedule_occurrences(id,schedule_id,due_ms,status) VALUES(?,?,?,?)`, row.id, row.schedule, row.due, row.status); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.Exec(`DELETE FROM harness_schedules WHERE id=?`, gone.Spec.ID); err != nil {
		t.Fatal(err)
	}
	// Retention follows deletion time: an old request deleted recently stays,
	// and an unstamped deletion (removed by another path) starts aging now.
	if _, err := s.db.Exec(`INSERT INTO harness_schedule_requests(request_key,schedule_id,spec,created_ms,deleted_ms) VALUES('stale',?,'{}',?,?),('fresh',?,'{}',?,?),('created-long-ago',?,'{}',?,?),('unstamped',?,'{}',?,0),('live',?,'{}',?,0)`, gone.Spec.ID, old, old, gone.Spec.ID, now.UnixMilli(), now.UnixMilli(), gone.Spec.ID, old, now.UnixMilli(), gone.Spec.ID, old, kept.Spec.ID, old); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO harness_schedule_deliveries(id,schedule_id,target,source,account,workspace,text,status,updated_ms) VALUES('orphan','x','{}','{}','a','w','t','delivered',?),('pending','x','{}','{}','a','w','t','ready',?)`, now.UnixMilli(), old); err != nil {
		t.Fatal(err)
	}
	maintained := false
	s.Maintenance = func(context.Context, time.Time) error { maintained = true; return nil }
	if err := s.Prune(ctx, now); err != nil || !maintained {
		t.Fatal(err, maintained)
	}
	count := func(query string, args ...any) int {
		t.Helper()
		var n int
		if err := s.db.QueryRow(query, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := count(`SELECT COUNT(*) FROM harness_schedule_occurrences WHERE schedule_id=?`, kept.Spec.ID); n != occurrencesPerSchedule {
		t.Fatal("per-task retention", n)
	}
	if n := count(`SELECT COUNT(*) FROM harness_schedule_occurrences WHERE id IN ('oldest-kept','orphan')`); n != 0 {
		t.Fatal("expired history kept", n)
	}
	if n := count(`SELECT COUNT(*) FROM harness_schedule_occurrences WHERE id='orphan-running'`); n != 1 {
		t.Fatal("running occurrence pruned")
	}
	if n := count(`SELECT COUNT(*) FROM harness_schedule_requests WHERE request_key<>'stale'`); n != 4 || count(`SELECT COUNT(*) FROM harness_schedule_requests`) != 4 {
		t.Fatal("tombstone retention", n)
	}
	if n := count(`SELECT COUNT(*) FROM harness_schedule_requests WHERE request_key='unstamped' AND deleted_ms=?`, now.UnixMilli()); n != 1 {
		t.Fatal("unstamped deletion did not start aging at prune time", n)
	}
	if n := count(`SELECT COUNT(*) FROM harness_schedule_deliveries`); n != 1 {
		t.Fatal("delivery retention", n)
	}
}

func TestScheduleLegacyNotifyWeChatMigratesOnOpen(t *testing.T) {
	ctx := context.Background()
	s := fixture(t, nil)
	v := mustCreate(t, s, Spec{Name: "legacy", Kind: "interval", EverySeconds: 60})
	legacy := v.Spec
	legacy.NotifyWeChat = "alice"
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`UPDATE harness_schedules SET spec=? WHERE id=?`, raw, v.Spec.ID); err != nil {
		t.Fatal(err)
	}
	reopened, err := New(ctx, s.db, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := currentSchedule(t, reopened, v.Spec.ID)
	if got.Spec.NotifyWeChat != "" || got.Spec.Notify == nil || *got.Spec.Notify != (NotificationTarget{Channel: "wechat", Conversation: "alice", Sender: "alice"}) || got.Revision != v.Revision {
		t.Fatal(got.Spec, got.Revision)
	}
	when := "failure"
	if _, err = reopened.Update(ctx, v.Spec.ID, got.Revision, Patch{NotifyWhen: &when}); err != nil {
		t.Fatal("upgraded legacy target cannot be edited", err)
	}
}

func TestResolveTimezone(t *testing.T) {
	env := map[string]string{}
	getenv := func(k string) string { return env[k] }
	link := func(target string, err error) func(string) (string, error) {
		return func(string) (string, error) { return target, err }
	}
	if got := resolveTimezone(getenv, link("", errors.New("none"))); got != FallbackTimezone {
		t.Fatal(got)
	}
	if got := resolveTimezone(getenv, link("/usr/share/zoneinfo/Europe/Berlin", nil)); got != "Europe/Berlin" {
		t.Fatal(got)
	}
	env["TZ"] = ":America/New_York"
	if got := resolveTimezone(getenv, link("/usr/share/zoneinfo/Europe/Berlin", nil)); got != "America/New_York" {
		t.Fatal(got)
	}
	env["DEERFLOW_TIMEZONE"] = "Asia/Tokyo"
	if got := resolveTimezone(getenv, nil); got != "Asia/Tokyo" {
		t.Fatal(got)
	}
	env["DEERFLOW_TIMEZONE"], env["TZ"] = "Not/AZone", "Local"
	if got := resolveTimezone(getenv, link("../zoneinfo/UTC", nil)); got != "UTC" {
		t.Fatal(got)
	}
}

func TestNotificationTextIsLocalizedAndOmitsSessionOnSuccess(t *testing.T) {
	spec := Spec{Name: "日报"}
	ok := NotificationText(spec, Occurrence{Outcome: Outcome{Status: "completed", SessionID: "s1", Text: "一切正常"}})
	if ok != "定时任务「日报」已完成\n\n一切正常" {
		t.Fatal(ok)
	}
	bad := NotificationText(spec, Occurrence{Trigger: "manual", Outcome: Outcome{Status: "needs_attention", SessionID: "s2"}})
	if !strings.Contains(bad, "手动运行") || !strings.Contains(bad, "需要处理") || !strings.Contains(bad, "会话：s2") {
		t.Fatal(bad)
	}
}

func TestScheduleSameWorkspaceRunsDoNotOverlap(t *testing.T) {
	var active, peak atomic.Int32
	s := fixture(t, func(context.Context, Spec, func(string) error) (Outcome, error) {
		n := active.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
		active.Add(-1)
		return Outcome{Status: "completed"}, nil
	})
	ctx := context.Background()
	workspace := t.TempDir()
	for _, name := range []string{"a", "b", "c"} {
		mustCreate(t, s, Spec{Name: name, Workspace: workspace, Kind: "interval", EverySeconds: 60})
	}
	due := time.Now().UnixMilli()
	if _, err := s.db.ExecContext(ctx, `UPDATE harness_schedules SET next_ms=?`, due); err != nil {
		t.Fatal(err)
	}
	if err := s.Tick(ctx, time.UnixMilli(due)); err != nil {
		t.Fatal(err)
	}
	if peak.Load() != 1 {
		t.Fatal("same-workspace occurrences overlapped", peak.Load())
	}
	h, err := s.History(ctx, "")
	if err != nil || len(h) != 3 {
		t.Fatal(h, err)
	}
}
