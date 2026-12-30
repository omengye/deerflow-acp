package automation

import (
	"errors"
	"testing"
	"time"
)

func TestHistoryPageCursorAndBuckets(t *testing.T) {
	ctx := t.Context()
	s := fixture(t, nil)
	if _, err := s.db.ExecContext(ctx, `INSERT INTO harness_schedule_occurrences
(id,schedule_id,due_ms,status,is_read,triage_state,notify_state) VALUES
 ('first','a',1,'completed',1,'',''),
 ('manual','a',2,'completed',1,'archived','suppressed'),
 ('quiet','b',2,'completed',0,'','suppressed'),
 ('skip','b',3,'skipped',0,'',''),
 ('active','a',4,'running',0,'','')`); err != nil {
		t.Fatal(err)
	}
	check := func(task, bucket, cursor string, limit int, more bool, want ...string) {
		t.Helper()
		got, hasMore, err := s.HistoryPage(ctx, task, bucket, cursor, limit)
		if err != nil || hasMore != more || len(got) != len(want) {
			t.Fatal(got, hasMore, err)
		}
		for i, id := range want {
			if got[i].ID != id || bucket != "" && got[i].TriageState != bucket {
				t.Fatal(got[i], id, bucket)
			}
		}
	}
	check("", "", "", 3, true, "active", "skip", "quiet")
	check("a", "archived", "", 1, true, "manual")
	check("a", "archived", "manual", 1, false, "first")
	check("", "auto_archived", "", 2, false, "skip", "quiet")
	check("a", "auto_archived", "", 2, false)
	if _, err := s.DeleteHistory(ctx, []string{"quiet"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO harness_schedule_occurrences(id,schedule_id,due_ms,status) VALUES ('new','b',5,'completed')`); err != nil {
		t.Fatal(err)
	}
	check("", "", "quiet", 3, false, "manual", "first")
	if _, _, err := s.HistoryPage(ctx, "", "unread", "", 10); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	if _, _, err := s.HistoryPage(ctx, "", "", "absent", 10); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if _, _, err := s.HistoryPage(ctx, "", "", "", 101); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
}

func TestDeleteHistoryAtomicAndProtected(t *testing.T) {
	ctx := t.Context()
	s := fixture(t, nil)
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE harness_executions(session_id TEXT, run_id TEXT, status TEXT);
INSERT INTO harness_executions VALUES ('shared','live','waiting_input');
INSERT INTO harness_schedule_occurrences(id,schedule_id,due_ms,status,triage_state,session_id,run_id) VALUES
 ('done','a',1,'completed','unread','shared','earlier'),
 ('running','a',2,'running','','',''),
 ('attention','a',3,'needs_attention','archived','',''),
 ('unknown','a',4,'unknown','archived','',''),
 ('pending','a',5,'completed','archived','shared','live'),
 ('flagged','a',6,'completed','needs_attention','',''),
 ('future','a',7,'completed','new_state','','')`); err != nil {
		t.Fatal(err)
	}
	events := 0
	s.OnEvent = func(e ScheduleEvent) {
		if e.Kind == "schedule_changed" {
			events++
		}
	}
	for _, bad := range [][]string{nil, {""}, {" "}, {"done", "done"}, make([]string, 101)} {
		if _, err := s.DeleteHistory(ctx, bad); !errors.Is(err, ErrInvalid) {
			t.Fatal(bad, err)
		}
	}
	for _, bad := range []string{"missing", "running", "attention", "unknown", "pending", "flagged", "future"} {
		if n, err := s.DeleteHistory(ctx, []string{"done", bad}); n != 0 || !errors.Is(err, ErrConflict) {
			t.Fatal(bad, n, err)
		}
	}
	if rows, err := s.History(ctx, ""); err != nil || len(rows) != 7 || events != 0 {
		t.Fatal(rows, events, err)
	}
	if n, err := s.DeleteHistory(ctx, []string{"done"}); n != 1 || err != nil || events != 1 {
		t.Fatal(n, events, err)
	}
}

func TestDeleteHistoryLegacySession(t *testing.T) {
	ctx := t.Context()
	s := fixture(t, nil)
	// Recreate the schema before history deletion was introduced. A legacy
	// receipt does not identify its run within the reused session.
	if _, err := s.db.ExecContext(ctx, `ALTER TABLE harness_schedule_occurrences DROP COLUMN history_deleted;
INSERT INTO harness_schedule_occurrences(id,schedule_id,due_ms,status,session_id,triage_state)
VALUES ('old','a',1,'completed','shared','archived');
CREATE TABLE harness_executions(session_id TEXT, run_id TEXT, status TEXT);
INSERT INTO harness_executions VALUES ('shared','live','suspended')`); err != nil {
		t.Fatal(err)
	}
	upgraded, err := New(ctx, s.db, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rows, err := upgraded.History(ctx, "a"); err != nil || len(rows) != 1 || rows[0].ID != "old" {
		t.Fatal(rows, err)
	}
	if _, err := upgraded.DeleteHistory(ctx, []string{"old"}); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE harness_executions SET status='completed'`); err != nil {
		t.Fatal(err)
	}
	if n, err := upgraded.DeleteHistory(ctx, []string{"old"}); err != nil || n != 1 {
		t.Fatal(n, err)
	}
}

func TestDeleteHistoryPreservesScheduleAndReuse(t *testing.T) {
	ctx := t.Context()
	s := fixture(t, nil)
	job, err := s.Create(ctx, Spec{Name: "Reuse", Workspace: t.TempDir(), Prompt: "check", Kind: "interval", EverySeconds: 3600, ReuseSession: true})
	if err != nil {
		t.Fatal(err)
	}
	id := job.Spec.ID
	if _, err := s.db.ExecContext(ctx, `INSERT INTO harness_schedule_occurrences
(id,schedule_id,due_ms,status,session_id,triage_state,text) VALUES
 ('done',?,1,'completed','shared','unread','result'),
 ('cancel',?,2,'cancelled','','archived',''),
 ('skip',?,3,'skipped','','auto_archived','')`, id, id, id); err != nil {
		t.Fatal(err)
	}
	if n, err := s.DeleteHistory(ctx, []string{"done", "cancel", "skip"}); n != 3 || err != nil {
		t.Fatal(n, err)
	}
	s, err = New(ctx, s.db, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rows, err := s.History(ctx, id); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
	if rows, counts, err := s.Inbox(ctx, 100); err != nil || len(rows) != 0 || counts["archived"]+counts["auto_archived"]+counts["unread"] != 0 {
		t.Fatal(rows, counts, err)
	}
	if n, err := s.UnreadCount(ctx); n != 0 || err != nil {
		t.Fatal(n, err)
	}
	if _, err := s.GetOccurrence(ctx, "done"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if n, err := s.SetTriage(ctx, []string{"done"}, "unread"); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	if got := currentSchedule(t, s, id); got.Last != nil || got.Revision != job.Revision || got.Next.UnixMilli() != job.Next.UnixMilli() {
		t.Fatal(got)
	}
	if _, err = s.RunNow(ctx, id, job.Revision); err != nil {
		t.Fatal(err)
	}
	if c, _, err := s.claim(ctx, time.Now()); err != nil || c == nil || c.previous != "shared" {
		t.Fatal(c, err)
	}
}
