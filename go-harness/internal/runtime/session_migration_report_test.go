package runtime

import (
	"database/sql"
	"testing"
)

func TestInspectEngineMigrationReadOnlyLegacy(t *testing.T) {
	ctx := t.Context()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err = db.ExecContext(ctx, `
CREATE TABLE harness_sessions(id TEXT PRIMARY KEY);
CREATE TABLE harness_runs(id TEXT PRIMARY KEY,session_id TEXT,status TEXT);
CREATE TABLE harness_executions(run_id TEXT PRIMARY KEY,status TEXT);
CREATE TABLE eino_background_tasks(id TEXT PRIMARY KEY,status TEXT,lease_expires_at INTEGER);
CREATE TABLE eino_task_notifications(id TEXT PRIMARY KEY);
CREATE TABLE harness_background_inbox(handled INTEGER);
INSERT INTO harness_sessions VALUES('legacy');
INSERT INTO harness_runs VALUES('old','legacy','completed'),('new','legacy','waiting_input');
INSERT INTO harness_executions VALUES('old','completed'),('new','waiting_input');
INSERT INTO eino_background_tasks VALUES('one','canceled',0),('two','unrecognized',0),('three','completed',123);
INSERT INTO eino_task_notifications VALUES('pending');
INSERT INTO harness_background_inbox VALUES(0),(1);
PRAGMA query_only=ON;`); err != nil {
		t.Fatal(err)
	}
	r, err := InspectEngineMigration(ctx, db)
	if err != nil || r.BindingVersion != 0 || r.EinoSessions != 1 || r.LegacyRuns != 2 || r.OpenLegacyRuns != 1 || r.OpenLegacyExecutions != 1 ||
		r.LegacyTasks != 3 || r.OpenLegacyTasks != 2 || r.OpenManagerTasks != 2 || r.PendingNotifications != 1 ||
		r.UnhandledInbox != 1 || r.PendingContinuations != 2 || r.CanRetireEino || !r.CanUseEinoOnly {
		t.Fatalf("inventory=%+v err=%v", r, err)
	}
	var changed bool
	if err = db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE name IN ('sessions','harness_session_engines','harness_node_meta'))`).Scan(&changed); err != nil || changed {
		t.Fatal("inspection changed the source schema", err)
	}
}

func TestInspectEngineMigrationGate(t *testing.T) {

	ctx := t.Context()
	store, _ := newSessionTestStore(t)
	s := NewService(store, nil, "test")
	x, err := s.NewSession(ctx, "owner", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	original := engineRun(t, store, x)
	if err = store.Finish(ctx, original, "end_turn", nil); err != nil {
		t.Fatal(err)
	}
	enableADK(t, store)
	inspect := func() EngineMigrationReport {
		t.Helper()
		r, err := s.Store.InspectEngineMigration(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if r := inspect(); !r.CanUseEinoOnly || r.CanRetireEino || r.OpenLegacyRuns != 0 || r.LegacyRuns != 1 {
		t.Fatal(r)
	}

	// Simulate the offline upgrade of a session without native messages.
	// The new binary must inspect its bindings without loading legacy codecs.
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	next, err := store.createEngineTx(ctx, tx, x.ID, EngineADK, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO harness_adk_imports(session_id,generation,source_head,native_count,native_head,snapshot_digest) VALUES(?,?,'',0,'',?)", x.ID, next.Generation, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if r := inspect(); r.CanUseEinoOnly || !r.CanRetireEino || r.RollbackCandidates != 1 || r.ImportedSessions != 1 || r.ADKGenerations != 1 || r.ADKSessions != 1 || r.EinoSessions != 0 {
		t.Fatal(r)
	}
	run := engineRun(t, s.Store, x)
	if r := inspect(); r.RollbackCandidates != 0 || r.CanUseEinoOnly {
		t.Fatalf("new admission must prevent a silent rollback: %+v", r)
	}
	if _, err = s.Store.db.ExecContext(ctx, "DELETE FROM harness_run_engines WHERE run_id=?", run); err != nil {
		t.Fatal(err)
	}
	if r := inspect(); r.InvalidBindings == 0 || r.CanRetireEino || r.CanUseEinoOnly {
		t.Fatal(r)
	}
}

func TestInspectEngineMigrationADKManagerTasks(t *testing.T) {
	ctx := t.Context()
	s, _ := newSessionTestStore(t)
	enableADK(t, s)
	x, err := s.CreateSession(ctx, "cwd", "model")
	if err != nil {
		t.Fatal(err)
	}
	id := engineRun(t, s, x)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := s.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO eino_background_tasks(id,executor_key,status,version,payload) VALUES(?,'fixture','pending',1,'{}')`, id)
	for _, tc := range []struct {
		status, runStatus string
		lease, open       int
	}{
		{"pending", "running", 0, 1},
		{"running", "running", 123, 1},
		{"waiting_input", "waiting_input", 0, 1},
		{"suspended", "running", 0, 1},
		{"unrecognized", "completed", 0, 1},
		{"completed", "completed", 123, 1},
		{"completed", "completed", 0, 0},
		{"failed", "failed", 0, 0},
		{"canceled", "cancelled", 0, 0},
	} {
		exec(`UPDATE eino_background_tasks SET status=?, lease_expires_at=? WHERE id=?`, tc.status, tc.lease, id)
		exec(`UPDATE harness_runs SET status=? WHERE id=?`, tc.runStatus, id)
		r, err := s.InspectEngineMigration(ctx)
		if err != nil || r.CanRetireEino != (tc.open == 0) || r.OpenManagerTasks != tc.open ||
			r.ADKSessions != 1 || r.LegacyTasks != 0 || r.OpenLegacyTasks != 0 || r.InvalidBindings != 0 {
			t.Errorf("status=%q lease=%d inventory=%+v err=%v", tc.status, tc.lease, r, err)
		}
	}

	// A host lease can survive independently of the native task lease.
	exec(`CREATE TABLE IF NOT EXISTS harness_background_child_leases (
		child_session_id TEXT PRIMARY KEY, task_id TEXT NOT NULL REFERENCES eino_background_tasks(id), attempt INTEGER NOT NULL)`)
	exec(`INSERT INTO harness_background_child_leases(child_session_id,task_id,attempt) VALUES(?,?,1)`, x.ID, id)
	if r, err := s.InspectEngineMigration(ctx); err != nil || r.OpenManagerTasks != 0 || r.BackgroundChildLeases != 1 || r.CanRetireEino {
		t.Fatalf("unreleased child lease: %+v err=%v", r, err)
	}
	exec(`DELETE FROM harness_background_child_leases WHERE task_id=?`, id)
	if r, err := s.InspectEngineMigration(ctx); err != nil || r.BackgroundChildLeases != 0 || !r.CanRetireEino {
		t.Fatalf("released child lease: %+v err=%v", r, err)
	}
}

func TestInspectEngineMigrationAutomaticContinuations(t *testing.T) {
	ctx := t.Context()
	s, _ := newSessionTestStore(t)
	enableADK(t, s)
	x, err := s.CreateSession(ctx, "cwd", "model")
	if err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := s.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	check := func(name string, pending int) {
		t.Helper()
		r, err := s.InspectEngineMigration(ctx)
		if err != nil || r.UnhandledInbox != 0 || r.PendingContinuations != pending || r.CanRetireEino != (pending == 0) {
			t.Errorf("%s: inventory=%+v err=%v", name, r, err)
		}
	}
	exec(`CREATE TABLE harness_background_inbox(notification_id TEXT PRIMARY KEY,parent_session_id TEXT,task_id TEXT,handled INTEGER);
		  CREATE TABLE harness_background_tree(task_id TEXT PRIMARY KEY,root_session_id TEXT,parent_task_id TEXT)`)
	exec(`INSERT INTO harness_background_inbox VALUES('note',?,'source',1)`, x.ID)
	check("read in UI before classification", 1)
	exec(`INSERT INTO harness_notification_work(notification_id,session_id,task_id,state,next_at)
		  VALUES('note',?,'source','queued',9223372036854775807)`, x.ID)
	for _, state := range []string{"queued", "waiting_resources", "waiting_parent", "blocked", "unknown", "admitted"} {
		exec(`UPDATE harness_notification_work SET state=?`, state)
		check(state, 1)
	}
	exec(`UPDATE harness_notification_work SET state='waiting_parent'`)
	exec(`INSERT INTO harness_background_tree VALUES('source',?,'parent')`, x.ID)
	check("parent task can resume", 1)
	exec(`UPDATE harness_background_tree SET parent_task_id=''`)
	check("root has no background parent", 0)
	for _, state := range []string{"ignored", "disabled", "stopped", "limit_reached", "budget_capped", "consumed"} {
		exec(`UPDATE harness_notification_work SET state=?`, state)
		check(state, 0)
	}
	exec(`UPDATE harness_notification_work SET task_id='other'`)
	check("consumption belongs to another task", 1)
	exec(`UPDATE harness_notification_work SET task_id='source',session_id='other'`)
	check("consumption belongs to another session", 1)

	// An immutable source wins even if scheduling metadata is missing.
	exec(`DELETE FROM harness_notification_work`)
	run := engineRun(t, s, x)
	exec(`UPDATE harness_runs SET status='completed' WHERE id=?`, run)
	exec(`INSERT INTO harness_continuation_sources
		  SELECT id,input_id,'note',session_id,'source',id,input_id,id,'digest','{}' FROM harness_runs WHERE id=?`, run)
	check("foreground source committed", 0)
	exec(`UPDATE harness_continuation_sources SET task_id='other'`)
	check("foreground source belongs to another task", 1)
	exec(`DELETE FROM harness_continuation_sources`)
	exec(`CREATE TABLE harness_background_continuation_sources(task_id TEXT PRIMARY KEY,notification_id TEXT UNIQUE);
		  INSERT INTO harness_background_continuation_sources VALUES('continuation','note')`)
	check("background source committed", 0)
	exec(`DROP TABLE harness_notification_work; DROP TABLE harness_continuation_sources; DROP TABLE harness_background_tree`)
	check("legacy snapshot with source only", 0)
	exec(`DROP TABLE harness_background_continuation_sources`)
	check("legacy snapshot without a decision", 1)
}

func TestInspectEngineMigrationRejectsUnknownSchema(t *testing.T) {
	s, _ := newSessionTestStore(t)
	ctx := t.Context()
	for _, q := range []string{
		"UPDATE harness_node_meta SET value='3' WHERE key='session_engines_version'",
		"DELETE FROM harness_node_meta WHERE key='session_engines_version'",
		"INSERT INTO eino_schema_migrations VALUES(2)",
	} {
		if _, err := s.db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
		if r, err := s.InspectEngineMigration(ctx); err == nil || r.CanRetireEino || r.CanUseEinoOnly {
			t.Fatalf("unsupported schema was allowed: %+v %v", r, err)
		}
	}
}
