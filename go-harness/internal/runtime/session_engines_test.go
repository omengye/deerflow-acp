package runtime

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/sessiondb"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

func enableADK(t *testing.T, s *Store) session.Service {
	t.Helper()
	svc, err := sessiondb.New(s.db)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.SetDefaultEngine(EngineADK); err != nil {
		t.Fatal(err)
	}
	return svc
}

func engineRowCount(t *testing.T, s *Store, query string, args ...any) int {
	t.Helper()
	var count int
	if err := s.db.QueryRowContext(t.Context(), query, args...).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func engineOwner(t *testing.T, s *Store, id string) EngineBinding {
	t.Helper()
	b, err := s.SessionEngine(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func engineRun(t *testing.T, s *Store, x harness.Session) string {
	t.Helper()
	id := NewID()
	if err := s.BeginRun(t.Context(), harness.RunRequest{Session: x, RunID: id, InputID: NewID(), Input: []harness.Content{{Type: "text", Text: "input"}}}); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestEngineBindingsUpgradeAndReopen(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "state.db")
	open := func() (*Store, *sqlite.Store) {
		db, err := sqlite.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		s, err := NewStore(ctx, db.DB())
		if err != nil {
			t.Fatal(err)
		}
		return s, db
	}
	s, db := open()
	old, err := s.CreateSession(ctx, "cwd", "model")
	if err != nil {
		t.Fatal(err)
	}
	origin := engineRun(t, s, old)
	if _, err = s.db.Exec(`DROP TRIGGER harness_bind_run_engine; DROP TABLE harness_adk_imports; DROP TABLE harness_run_engines; DROP TABLE harness_session_engines;DELETE FROM harness_node_meta WHERE key='session_engines_version'`); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	s, db = open()
	if engineRowCount(t, s, `SELECT COUNT(*) FROM sqlite_master WHERE name IN ('sessions','events','app_states','user_states')`) != 0 {
		t.Fatal("ADK tables in legacy database")
	}
	if err = s.SetDefaultEngine("unknown"); !errors.Is(err, harness.ErrInvalidInput) {
		t.Fatal(err)
	}
	enableADK(t, s)
	fresh, err := s.CreateSession(ctx, "cwd", "model")
	if err != nil {
		t.Fatal(err)
	}
	freshOwner := engineOwner(t, s, fresh.ID)
	if freshOwner.Engine != EngineADK || freshOwner.NativeSessionID != fresh.ID || freshOwner.UserID != s.nodeID || freshOwner.AppName != adkAppName {
		t.Fatalf("bad ADK owner %+v", freshOwner)
	}
	run := engineRun(t, s, fresh)
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	s, db = open()
	defer db.Close()
	if enabled, e := s.HasADKSessions(ctx); e != nil || !enabled {
		t.Fatal(enabled, e)
	}
	for id, want := range map[string]EngineBinding{origin: engineBinding(EngineEino, s.nodeID, old.ID, 1), run: freshOwner} {
		got, e := s.RunEngine(ctx, id)
		if e != nil || got != want || engineOwner(t, s, want.NativeSessionID) != want {
			t.Fatal(got, want, e)
		}
	}
	if err = s.ReconcileInterrupted(ctx); err != nil {
		t.Fatal(err)
	}
	if engineRowCount(t, s, `SELECT COUNT(*) FROM harness_runs WHERE status='failed' AND stop_reason='interrupted'`) != 2 {
		t.Fatal("interrupted inputs should not be replayed")
	}
	if _, err = s.db.Exec(`DELETE FROM harness_run_engines WHERE run_id=?`, run); err != nil {
		t.Fatal(err)
	}
	if _, err = NewStore(ctx, s.db); err != nil {
		t.Fatal(err)
	}
	if _, err = s.RunEngine(ctx, run); !errors.Is(err, harness.ErrNotFound) {
		t.Fatalf("must not guess missing run owner: %v", err)
	}
	next, err := s.CreateSession(ctx, "cwd", "model")
	if err != nil || engineOwner(t, s, next.ID).Engine != EngineEino {
		t.Fatalf("default did not revert: %v", err)
	}
}

func TestEngineBindingsNativeAtomicity(t *testing.T) {
	s, _ := newSessionTestStore(t)
	ctx := t.Context()
	if err := s.SetDefaultEngine(EngineADK); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateSession(ctx, "cwd", "model"); err == nil || engineRowCount(t, s, "SELECT COUNT(*) FROM harness_sessions") != 0 {
		t.Fatal("missing native schema left host session")
	}
	svc := enableADK(t, s)
	x, err := s.CreateSession(ctx, "cwd", "model")
	if err != nil {
		t.Fatal(err)
	}
	b := engineOwner(t, s, x.ID)
	if _, err = svc.Create(ctx, &session.CreateRequest{AppName: b.AppName, UserID: "other", SessionID: b.NativeSessionID}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`CREATE TRIGGER reject_delete BEFORE DELETE ON harness_sessions BEGIN SELECT RAISE(ABORT,'test'); END`); err != nil {
		t.Fatal(err)
	}
	if err = s.discardUnstartedSession(ctx, x.ID); err == nil {
		t.Fatal("expected deletion rollback")
	}
	if engineRowCount(t, s, `SELECT COUNT(*) FROM sessions`) != 2 {
		t.Fatal("native deletion escaped host rollback")
	}
	if _, err = s.db.Exec("DROP TRIGGER reject_delete"); err != nil {
		t.Fatal(err)
	}
	if err = s.discardUnstartedSession(ctx, x.ID); err != nil {
		t.Fatal(err)
	}
	if engineRowCount(t, s, `SELECT COUNT(*) FROM sessions WHERE user_id='other'`) != 1 || engineRowCount(t, s, `SELECT COUNT(*) FROM sessions`) != 1 {
		t.Fatal("native deletion not scoped")
	}
	x, err = s.CreateSession(ctx, "cwd", "model")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec("DELETE FROM sessions WHERE id=?", x.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.BeginRun(ctx, harness.RunRequest{Session: x, RunID: "missing", InputID: "missing"}); !errors.Is(err, harness.ErrExecutionConflict) || engineRowCount(t, s, "SELECT COUNT(*) FROM harness_runs") != 0 {
		t.Fatalf("missing history was accepted: %v", err)
	}
}

func nativeHistory(t *testing.T, svc session.Service, b EngineBinding) session.Session {
	t.Helper()
	resp, err := svc.Get(t.Context(), &session.GetRequest{AppName: b.AppName, UserID: b.UserID, SessionID: b.NativeSessionID})
	if err != nil {
		t.Fatal(err)
	}
	return resp.Session
}

func nativeText(ctx context.Context, invocation, author, role, text string) *session.Event {
	event := session.NewEvent(ctx, invocation)
	event.Author = author
	event.Content = &genai.Content{Role: role, Parts: []*genai.Part{{Text: text}}}
	return event
}

func TestADKConversationBranchesPreserveOwnership(t *testing.T) {
	ctx := t.Context()
	store, _ := newSessionTestStore(t)
	svc := enableADK(t, store)
	host := NewService(store, nil, "test")
	x, err := host.NewSession(ctx, "owner", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	first := engineOwner(t, store, x.ID)
	native := nativeHistory(t, svc, first)
	if err = store.SetDefaultEngine(EngineEino); err != nil {
		t.Fatal(err)
	}
	var originalRun string
	for _, text := range []string{"one", "two"} {
		run := engineRun(t, store, x)
		if originalRun == "" {
			originalRun = run
		}
		for _, e := range []*session.Event{nativeText(ctx, run, "user", "user", text), nativeText(ctx, run, "lead", "model", "answer "+text)} {
			e.Timestamp = time.Unix(1700000000+int64(native.Events().Len()), 0)
			e.Actions.StateDelta["deerflow_pending_test"] = "grant"
			e.CustomMetadata = map[string]any{"deerflow_responses_bindings_v1": "private"}
			if e.Author != "user" {
				e.Content.Parts = append(e.Content.Parts, &genai.Part{Thought: true, Text: "private"})
				e.Content.Parts[0].ThoughtSignature = []byte("private")
			}
			if err = svc.AppendEvent(ctx, native, e); err != nil {
				t.Fatal(err)
			}
		}
		if err = store.Finish(ctx, run, "end_turn", nil); err != nil {
			t.Fatal(err)
		}
	}
	state, err := host.ConversationTurns(ctx, "owner", x.ID)
	if err != nil || len(state.Turns) != 2 {
		t.Fatalf("state=%+v err=%v", state, err)
	}
	req := ConversationBranchRequest{SessionID: x.ID, ExpectedHeadEventID: state.HeadEventID, TargetEventID: state.Turns[0].EventID, OperationID: "fork"}
	fork, err := host.BranchConversation(ctx, "owner", req, false)
	if err != nil || len(fork.Turns) != 1 {
		t.Fatal(fork, err)
	}
	forkOwner := engineOwner(t, store, fork.SessionID)
	if forkOwner.Engine != EngineADK || forkOwner.NativeSessionID == first.NativeSessionID {
		t.Fatal(forkOwner)
	}
	check := func(b EngineBinding) {
		n := nativeHistory(t, svc, b)
		if n.Events().Len() != 2 || n.Events().At(0).Content.Parts[0].Text != "one" || n.Events().At(1).Content.Parts[0].Text != "answer one" {
			t.Fatalf("wrong prefix %v", n.Events())
		}
		if e := n.Events().At(1); len(e.CustomMetadata) != 0 || len(e.Content.Parts) != 1 || len(e.Content.Parts[0].ThoughtSignature) != 0 {
			t.Fatal("private state leaked to fresh history")
		}
		if _, err := n.State().Get("deerflow_pending_test"); !errors.Is(err, session.ErrStateKeyNotExist) {
			t.Fatalf("prior grants copied: %v", err)
		}
	}
	check(forkOwner)
	req.OperationID = "rewind"
	rewound, err := host.BranchConversation(ctx, "owner", req, true)
	if err != nil || len(rewound.Turns) != 1 || rewound.HeadEventID == state.HeadEventID {
		t.Fatal(rewound, err)
	}
	current := engineOwner(t, store, x.ID)
	if current.Generation != 2 || current.NativeSessionID == first.NativeSessionID {
		t.Fatal(current)
	}
	check(current)
	if got, e := store.RunEngine(ctx, originalRun); e != nil || got != first {
		t.Fatalf("historical owner changed: %+v %v", got, e)
	}
	if n := nativeHistory(t, svc, first).Events().Len(); n != 4 {
		t.Fatal(n)
	}
	if _, err = host.BranchConversation(ctx, "owner", req, true); err != nil || engineOwner(t, store, x.ID) != current {
		t.Fatalf("idempotency: %v", err)
	}
	req.OperationID = "stale"
	if _, err = host.BranchConversation(ctx, "owner", req, true); !errors.Is(err, harness.ErrExecutionConflict) {
		t.Fatal(err)
	}
	req.OperationID = "empty"
	req.TargetEventID = ""
	req.ExpectedHeadEventID = rewound.HeadEventID
	empty, err := host.BranchConversation(ctx, "owner", req, true)
	if err != nil || len(empty.Turns) != 0 || nativeHistory(t, svc, engineOwner(t, store, x.ID)).Events().Len() != 0 {
		t.Fatal(empty, err)
	}
	if missing, _, e := store.purgeSession(ctx, x.ID, false); e != nil || missing {
		t.Fatalf("delete: %v %v", missing, e)
	}
	check(forkOwner)
	if engineRowCount(t, store, "SELECT count(*) FROM sessions") != 1 || engineRowCount(t, store, "SELECT count(*) FROM events") != 2 {
		t.Fatal("orphan ADK generation")
	}
}

func TestMigrateConversationToADK(t *testing.T) {
	ctx, native, s, x := branchFixture(t)
	branchTurn(t, ctx, native, s, x, "first")
	branchTurn(t, ctx, native, s, x, "second")
	state, err := s.ConversationTurns(ctx, "owner", x.ID)
	if err != nil || len(state.Turns) != 2 {
		t.Fatal(state, err)
	}
	svc := enableADK(t, s.Store)
	if _, err = s.MigrateConversationToADK(ctx, "owner", x.ID, "stale"); !errors.Is(err, harness.ErrExecutionConflict) {
		t.Fatalf("stale migration: %v", err)
	}
	if engineOwner(t, s.Store, x.ID).Engine != EngineEino {
		t.Fatal("stale migration changed owner")
	}
	before := engineRowCount(t, s.Store, "SELECT COUNT(*) FROM eino_session_events WHERE session_id=?", x.ID)
	migrated, err := s.MigrateConversationToADK(ctx, "owner", x.ID, state.HeadEventID)
	if err != nil || len(migrated.Turns) != 2 || migrated.HeadEventID == state.HeadEventID {
		t.Fatal(migrated, err)
	}
	b := engineOwner(t, s.Store, x.ID)
	if b.Engine != EngineADK || b.Generation != 2 {
		t.Fatal(b)
	}
	history := nativeHistory(t, svc, b)
	if history.Events().Len() != 4 || history.Events().At(0).Content.Parts[0].Text != "first" || history.Events().At(2).Content.Parts[0].Text != "second" {
		t.Fatalf("invalid history: %+v", history.Events())
	}
	for i, turn := range state.Turns {
		r, err := s.Store.RunEngine(ctx, turn.runID)
		if err != nil || r.Engine != EngineEino || turn.EventID != migrated.Turns[i].EventID {
			t.Fatal(r, err)
		}
	}
	if _, err = s.MigrateConversationToADK(ctx, "owner", x.ID, state.HeadEventID); err != nil || engineOwner(t, s.Store, x.ID) != b {
		t.Fatal("migration retry", err)
	}
	if engineRowCount(t, s.Store, "SELECT COUNT(*) FROM eino_session_events WHERE session_id=?", x.ID) != before {
		t.Fatal("legacy bytes modified")
	}
	req := ConversationBranchRequest{SessionID: x.ID, ExpectedHeadEventID: migrated.HeadEventID, TargetEventID: migrated.Turns[0].EventID, OperationID: "migrated-fork"}
	fork, err := s.BranchConversation(ctx, "owner", req, false)
	if err != nil || len(fork.Turns) != 1 {
		t.Fatal(fork, err)
	}
	if nativeHistory(t, svc, engineOwner(t, s.Store, fork.SessionID)).Events().Len() != 2 {
		t.Fatal("unexpected fork of imported history")
	}
}

func TestMigrateConversationToADKRejectsUnsettled(t *testing.T) {
	ctx, _, s, x := branchFixture(t)
	run := engineRun(t, s.Store, x)
	enableADK(t, s.Store)
	for _, status := range []string{"running", "pending", "waiting_input", "needs_reconciliation", "unknown"} {
		if _, err := s.Store.db.Exec("UPDATE harness_runs SET status=? WHERE id=?", status, run); err != nil {
			t.Fatal(err)
		}
		if _, err := s.MigrateConversationToADK(ctx, "owner", x.ID, ""); !errors.Is(err, harness.ErrBusy) {
			t.Fatalf("%s: %v", status, err)
		}
		if engineOwner(t, s.Store, x.ID).Engine != EngineEino || engineRowCount(t, s.Store, "SELECT count(*) FROM sessions") != 0 {
			t.Fatal("in-flight migration left state")
		}
	}
}
