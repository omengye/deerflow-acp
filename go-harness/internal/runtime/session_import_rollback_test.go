package runtime

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"google.golang.org/genai"
)

func TestADKParentRefusesPreCatalogWorker(t *testing.T) {
	f := newBackgroundHostWithEngine(t, "", EngineADK)
	if err := f.create(); !errors.Is(err, ErrADKUpgradeRequired) {
		t.Fatalf("pre-catalog worker accepted: %v", err)
	}
	for _, query := range []string{
		"SELECT COUNT(*) FROM eino_background_tasks WHERE id=?",
		"SELECT COUNT(*) FROM harness_background_bindings WHERE task_id=?",
		"SELECT COUNT(*) FROM harness_runs WHERE id=?",
		"SELECT COUNT(*) FROM budget_members WHERE id=?",
	} {
		if engineRowCount(t, f.store, query, f.binding.TaskID) != 0 {
			t.Fatalf("partial worker state in %s", query)
		}
	}
	if engineRowCount(t, f.store, "SELECT COUNT(*) FROM harness_sessions WHERE id=?", f.binding.ChildSessionID) != 0 {
		t.Fatal("unexpected child session")
	}
}

func TestADKParentWorkerOwnership(t *testing.T) {
	ctx := t.Context()
	f := newBackgroundTargetFixture(t, false).owner
	s, err := NewStore(ctx, f.store.db)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ session, run, engine string }{{f.binding.ParentSessionID, f.binding.OriginRunID, EngineADK}, {f.binding.ChildSessionID, f.binding.TaskID, EngineADK}} {
		b, err := s.RunEngine(ctx, tc.run)
		if err != nil || b != engineOwner(t, s, tc.session) || b.Engine != tc.engine {
			t.Fatalf("%s: %+v %v", tc.engine, b, err)
		}
	}
	if engineRowCount(t, s, `SELECT COUNT(*) FROM budget_members WHERE id=? AND root_id=?`, f.binding.TaskID, f.binding.RootBudgetID) != 1 {
		t.Fatal("child lost root budget")
	}
	r, err := s.InspectEngineMigration(ctx)
	if err != nil || r.OpenLegacyTasks != 0 || r.LegacyTasks != 0 || r.EinoSessions != 0 || r.OpenManagerTasks != 1 || r.CanRetireEino {
		t.Fatal(r, err)
	}
}

func TestEngineBindingsUpgradeV1(t *testing.T) {
	s, _ := newSessionTestStore(t)
	x, err := s.CreateSession(t.Context(), "cwd", "model")
	if err != nil {
		t.Fatal(err)
	}
	run := engineRun(t, s, x)
	_, err = s.db.Exec(`DROP TRIGGER harness_bind_run_engine; DROP TABLE harness_adk_imports;
        UPDATE harness_node_meta SET value='1' WHERE key='session_engines_version'`)
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.InspectEngineMigration(t.Context())
	if err != nil || r.BindingVersion != 1 || r.CanRetireEino {
		t.Fatal(r, err)
	}
	s, err = NewStore(t.Context(), s.db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.RunEngine(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	if engineRowCount(t, s, `SELECT COUNT(*) FROM sqlite_master WHERE name='harness_bind_run_engine'`) != 1 {
		t.Fatal("admission trigger not installed")
	}
}

func TestADKConversationRejectsCrossSessionMedia(t *testing.T) {
	ctx := t.Context()
	store, _ := newSessionTestStore(t)
	svc := enableADK(t, store)
	host := NewService(store, nil, "test")
	x, err := host.NewSession(ctx, "owner", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b := engineOwner(t, store, x.ID)
	first := nativeHistory(t, svc, b)
	run := engineRun(t, store, x)
	ref := harness.AssetRef{ID: "foreign", SessionID: "another", Name: "secret.png", Kind: harness.AssetImage, SHA256: strings.Repeat("a", 64), MimeType: "image/png", Size: 10}
	metadata, _ := json.Marshal(ref)
	input := nativeText(ctx, run, "user", "user", "ask")
	input.Content.Parts = append(input.Content.Parts, &genai.Part{FileData: &genai.FileData{DisplayName: string(metadata), FileURI: harness.AssetURI(ref), MIMEType: ref.MimeType}})
	if err = svc.AppendEvent(ctx, first, input); err != nil {
		t.Fatal(err)
	}
	if err = svc.AppendEvent(ctx, first, nativeText(ctx, run, "lead", "model", "answer")); err != nil {
		t.Fatal(err)
	}
	if err = store.Finish(ctx, run, "end_turn", nil); err != nil {
		t.Fatal(err)
	}
	state, err := host.ConversationTurns(ctx, "owner", x.ID)
	if err != nil || len(state.Turns) != 1 {
		t.Fatal(state, err)
	}
	for _, rewind := range []bool{false, true} {
		req := ConversationBranchRequest{SessionID: x.ID, ExpectedHeadEventID: state.HeadEventID, TargetEventID: state.Turns[0].EventID, OperationID: NewID()}
		if _, err = host.BranchConversation(ctx, "owner", req, rewind); !errors.Is(err, harness.ErrPermissionDenied) {
			t.Fatal("foreign media was accepted", err)
		}
		if engineOwner(t, store, x.ID) != b || engineRowCount(t, store, "SELECT COUNT(*) FROM sessions") != 1 {
			t.Fatal("failed operation changed owner")
		}
	}
}
