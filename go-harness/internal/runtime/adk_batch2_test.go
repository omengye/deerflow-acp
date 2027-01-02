package runtime

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/sessiondb"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

func TestADKNativeHeadAndSummaryHeadDetectDrift(t *testing.T) {
	ctx := t.Context()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "adk-head.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s, err := NewStore(ctx, db.DB())
	if err != nil {
		t.Fatal(err)
	}
	svc, err := sessiondb.New(db.DB())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetDefaultEngine(EngineADK); err != nil {
		t.Fatal(err)
	}
	x, err := s.CreateSession(ctx, t.TempDir(), "model")
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.SessionEngine(ctx, x.ID)
	if err != nil {
		t.Fatal(err)
	}
	readHeads := func() (ExecutionNativeHead, ExecutionNativeHead) {
		tx, err := db.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		nh, err := executionNativeHead(ctx, tx, x.ID)
		if err != nil {
			t.Fatal(err)
		}
		sh, err := executionSummaryHead(ctx, tx, x.ID)
		if err != nil {
			t.Fatal(err)
		}
		return nh, sh
	}

	h0, s0 := readHeads()
	if h0.Sequence != 0 || h0.EventID != "" || s0.Sequence != 0 {
		t.Fatalf("expected empty heads, got native=%+v summary=%+v", h0, s0)
	}

	loaded, err := svc.Get(ctx, &session.GetRequest{AppName: b.AppName, UserID: b.UserID, SessionID: b.NativeSessionID})
	if err != nil {
		t.Fatal(err)
	}
	ev1 := session.NewEvent(ctx, "inv1")
	ev1.ID = "ev-1"
	ev1.Author = "user"
	ev1.Content = genai.NewContentFromText("hello", genai.RoleUser)
	if err := svc.AppendEvent(ctx, loaded.Session, ev1); err != nil {
		t.Fatal(err)
	}
	h1, s1 := readHeads()
	if h1.Sequence != 1 || h1.EventID != "ev-1" || h1.Digest == "" || s1.Sequence != 0 {
		t.Fatalf("unexpected heads after ev1: native=%+v summary=%+v", h1, s1)
	}

	ev2 := session.NewEvent(ctx, "inv1")
	ev2.ID = "ev-compact"
	ev2.Author = "user"
	ev2.Actions.Compaction = &session.EventCompaction{
		CompactedContent: genai.NewContentFromText("summary", genai.RoleModel),
	}
	if err := svc.AppendEvent(ctx, loaded.Session, ev2); err != nil {
		t.Fatal(err)
	}
	h2, s2 := readHeads()
	if h2.Sequence != 2 || h2.EventID != "ev-compact" || h2.Digest == h1.Digest || s2.Sequence != 1 || s2.EventID != "ev-compact" || s2.Digest == "" {
		t.Fatalf("unexpected heads after compaction: native=%+v summary=%+v", h2, s2)
	}
}

func TestEndExecutionAttemptUnresumableTerminatesCleanly(t *testing.T) {
	ctx := t.Context()
	f := newExecutionFixture(t)
	f.pending(t)
	f.suspend(t)
	resumed := f.resume(t, "owner")
	tx, err := f.s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	state, err := f.s.endExecutionAttemptTx(ctx, tx, resumed, harness.ExecutionStopFailed, "role changed", harness.ErrExecutionUnresumable)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if state.Status != harness.ExecutionFailed || state.Resumable {
		t.Fatalf("expected terminal failed state on ErrExecutionUnresumable, got %+v", state)
	}
}

func TestTerminalLegacyBackgroundChildAllowsUpgradeAndPersonalHomeADKUsed(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "upgrade-bg.sqlite")
	db, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s, err := NewStore(ctx, db.DB())
	if err != nil {
		t.Fatal(err)
	}
	svc, err := sessiondb.New(db.DB())
	if err != nil {
		t.Fatal(err)
	}

	// Create a legacy background child session (eino) before switching default to ADK.
	child, err := s.CreateSession(ctx, t.TempDir(), "model")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetDefaultEngine(EngineADK); err != nil {
		t.Fatal(err)
	}
	parent, err := s.CreateSession(ctx, t.TempDir(), "model")
	if err != nil {
		t.Fatal(err)
	}

	// Create background bindings + terminal background task linking child to ADK parent.
	if _, err := db.DB().ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS harness_background_bindings (
			task_id TEXT PRIMARY KEY, parent_session_id TEXT NOT NULL, child_session_id TEXT NOT NULL,
			origin_run_id TEXT NOT NULL, origin_tool_call_id TEXT NOT NULL, intent_hash TEXT NOT NULL, payload BLOB NOT NULL
		)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().ExecContext(ctx,
		`INSERT INTO harness_runs(id,session_id,input_id,status,stop_reason,error,created_at,updated_at) VALUES('bg-1',?,'in-1','completed','end_turn','','2027-01-01T00:00:00Z','2027-01-01T00:00:00Z')`,
		child.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().ExecContext(ctx,
		`INSERT INTO eino_background_tasks(id,executor_key,status,version,lease_expires_at,payload) VALUES('bg-1','subagent','completed',1,0,'{}')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().ExecContext(ctx,
		`INSERT INTO harness_background_bindings(task_id,parent_session_id,child_session_id,origin_run_id,origin_tool_call_id,intent_hash,payload) VALUES('bg-1',?,?,'run-0','call-0','','{}')`,
		parent.ID, child.ID); err != nil {
		t.Fatal(err)
	}

	rep, err := s.InspectEngineMigration(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if rep.EinoSessions != 1 || rep.TerminalLegacyBackgroundSessions != 1 || !rep.CanRetireEino {
		t.Fatalf("expected terminal legacy background child to allow retirement: %+v", rep)
	}
	if err := CheckADKUpgrade(ctx, path); err != nil {
		t.Fatalf("CheckADKUpgrade blocked on terminal legacy background child: %v", err)
	}

	// If the background task is still running, it must block upgrade.
	if _, err := db.DB().ExecContext(ctx, `UPDATE eino_background_tasks SET status='running' WHERE id='bg-1'`); err != nil {
		t.Fatal(err)
	}
	if err := CheckADKUpgrade(ctx, path); !errors.Is(err, ErrADKUpgradeRequired) {
		t.Fatalf("expected running legacy background child to block upgrade, got %v", err)
	}

	// Verify personal_home treats an ADK session with ADK events as used.
	if _, err := db.DB().ExecContext(ctx, `UPDATE eino_background_tasks SET status='completed' WHERE id='bg-1'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().ExecContext(ctx, `INSERT OR IGNORE INTO harness_session_configs(session_id,approval_mode,subagents,version,role_config) VALUES(?,'auto',1,1,'{}')`, parent.ID); err != nil {
		t.Fatal(err)
	}
	b, err := s.SessionEngine(ctx, parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := svc.Get(ctx, &session.GetRequest{AppName: b.AppName, UserID: b.UserID, SessionID: b.NativeSessionID})
	if err != nil {
		t.Fatal(err)
	}
	ev := session.NewEvent(ctx, "inv")
	ev.Author = "user"
	ev.Content = genai.NewContentFromText("hi", genai.RoleUser)
	if err := svc.AppendEvent(ctx, loaded.Session, ev); err != nil {
		t.Fatal(err)
	}
	home := PersonalHome{MainSessionID: parent.ID, MainOrigin: "auto"}
	tx, err := db.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := resolveHomeTx(ctx, tx, &home); err != nil {
		t.Fatal(err)
	}
	if home.Unused == nil || *home.Unused {
		t.Fatalf("expected ADK session with events to be marked used, got home=%+v", home)
	}
}
