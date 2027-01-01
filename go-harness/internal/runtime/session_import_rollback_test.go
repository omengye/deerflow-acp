package runtime

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/sessiondb"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
	"google.golang.org/genai"
)

func TestADKParentWorkerOwnership(t *testing.T) {
	ctx := t.Context()
	f := newBackgroundHostWithEngine(t, "", EngineADK)
	if err := f.create(); err != nil {
		t.Fatal(err)
	}
	f.start(t)
	if err := f.begin(f.scope); err != nil {
		t.Fatal(err)
	}
	s, err := NewStore(ctx, f.store.db)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ session, run, engine string }{{f.binding.ParentSessionID, f.binding.OriginRunID, EngineADK}, {f.binding.ChildSessionID, f.binding.TaskID, EngineEino}} {
		b, err := s.RunEngine(ctx, tc.run)
		if err != nil || b != engineOwner(t, s, tc.session) || b.Engine != tc.engine {
			t.Fatalf("%s: %+v %v", tc.engine, b, err)
		}
	}
	if engineRowCount(t, s, `SELECT COUNT(*) FROM budget_members WHERE id=? AND root_id=?`, f.binding.TaskID, f.binding.RootBudgetID) != 1 {
		t.Fatal("child lost root budget")
	}
	r, err := s.InspectEngineMigration(ctx)
	if err != nil || r.OpenLegacyTasks != 1 || r.CanRetireEino {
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

func TestRollbackConversationImport(t *testing.T) {
	ctx, native, s, x := branchFixture(t)
	branchTurn(t, ctx, native, s, x, "first")
	branchTurn(t, ctx, native, s, x, "second")
	original, err := s.ConversationTurns(ctx, "owner", x.ID)
	if err != nil {
		t.Fatal(err)
	}
	enableADK(t, s.Store)
	migrate := func() ConversationState {
		t.Helper()
		state, err := s.MigrateConversationToADK(ctx, "owner", x.ID, original.HeadEventID)
		if err != nil {
			t.Fatal(err)
		}
		return state
	}
	imported := migrate()
	undo := func(head string) error { return s.RollbackConversationImport(ctx, "owner", x.ID, head) }
	if err = undo("stale"); !errors.Is(err, harness.ErrExecutionConflict) {
		t.Fatal(err)
	}
	if err = undo(imported.HeadEventID); err != nil {
		t.Fatal(err)
	}
	if err = undo(imported.HeadEventID); err != nil {
		t.Fatal(err)
	}
	result, err := s.ConversationTurns(ctx, "owner", x.ID)
	if err != nil || result.HeadEventID != original.HeadEventID || len(result.Turns) != len(original.Turns) {
		t.Fatal(result, err)
	}
	for i, t0 := range original.Turns {
		if result.Turns[i] != t0 {
			t.Fatal("changed display or model boundary")
		}
	}
	r, err := s.Store.InspectEngineMigration(ctx)
	if err != nil || r.RevertedImports != 1 || r.ImportedSessions != 0 || r.CanUseEinoOnly || r.CanRetireEino {
		t.Fatal(r, err)
	}
	again := migrate()
	if again.HeadEventID == imported.HeadEventID || engineOwner(t, s.Store, x.ID).Generation != 3 {
		t.Fatal(again)
	}
	if err = undo(imported.HeadEventID); !errors.Is(err, harness.ErrExecutionConflict) {
		t.Fatal("stale request undid new generation", err)
	}
	if err = undo(again.HeadEventID); err != nil {
		t.Fatal(err)
	}
	check := branchTurn(t, ctx, native, s, x, "resume")
	if len(check.input) != 5 || check.input[0].Content != "first" || check.input[2].Content != "second" {
		t.Fatal("Eino projection lost")
	}
}

func TestRollbackConversationImportRefusesPostImportChanges(t *testing.T) {
	for _, variant := range []string{"admission", "native append", "native mutation", "source mutation", "display append", "missing owner", "forged head", "forged count"} {
		t.Run(variant, func(t *testing.T) {
			ctx, native, s, x := branchFixture(t)
			branchTurn(t, ctx, native, s, x, "first")
			original, err := s.ConversationTurns(ctx, "owner", x.ID)
			if err != nil {
				t.Fatal(err)
			}
			svc := enableADK(t, s.Store)
			state, err := s.MigrateConversationToADK(ctx, "owner", x.ID, original.HeadEventID)
			if err != nil {
				t.Fatal(err)
			}
			b := engineOwner(t, s.Store, x.ID)
			switch variant {
			case "admission":
				run := engineRun(t, s.Store, x)
				err = s.Store.Finish(ctx, run, "cancelled", nil)
			case "native append":
				err = svc.AppendEvent(ctx, nativeHistory(t, svc, b), nativeText(ctx, "new", "user", "user", "later"))
			case "native mutation":
				_, err = s.Store.db.Exec("UPDATE events SET author='changed' WHERE author='user'")
			case "source mutation":
				_, err = s.Store.db.Exec("UPDATE eino_session_events SET payload='changed' WHERE kind='message'")
			case "display append":
				_, err = s.Store.db.Exec("INSERT INTO harness_events(session_id,run_id,event) VALUES(?,'audit','{}')", x.ID)
			case "missing owner":
				_, err = s.Store.db.Exec("DELETE FROM harness_run_engines WHERE session_id=?", x.ID)
			case "forged head":
				_, err = s.Store.db.Exec("UPDATE harness_adk_imports SET source_head='wrong' WHERE session_id=?", x.ID)
			case "forged count":
				_, err = s.Store.db.Exec("UPDATE harness_adk_imports SET native_count=0 WHERE session_id=?", x.ID)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err = s.MigrateConversationToADK(ctx, "owner", x.ID, original.HeadEventID); !errors.Is(err, harness.ErrExecutionConflict) {
				t.Fatal("stale retry reported success", err)
			}
			switch variant {
			case "admission", "native append", "missing owner", "forged head", "forged count":
				if r, e := s.Store.InspectEngineMigration(ctx); e != nil || r.RollbackCandidates != 0 {
					t.Fatal("invalid rollback candidate", r, e)
				}
			}
			if err = s.RollbackConversationImport(ctx, "owner", x.ID, state.HeadEventID); !errors.Is(err, harness.ErrExecutionConflict) {
				t.Fatal("unsafe rollback", err)
			}
			if engineOwner(t, s.Store, x.ID) != b {
				t.Fatal("owner changed")
			}
		})
	}
}

func TestMigrateConversationToADKPrivateAndDamagedHistory(t *testing.T) {
	for _, variant := range []string{"private", "corrupt", "orphan tool"} {
		t.Run(variant, func(t *testing.T) {
			ctx, native, s, x := branchFixture(t)
			branchTurn(t, ctx, native, s, x, "first")
			state, err := s.ConversationTurns(ctx, "owner", x.ID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = sessiondb.New(s.Store.db); err != nil {
				t.Fatal(err)
			}
			var data []byte
			if err = s.Store.db.QueryRow("SELECT payload FROM eino_session_events WHERE kind='message' ORDER BY seq DESC LIMIT 1").Scan(&data); err != nil {
				t.Fatal(err)
			}
			e, err := sqlite.DecodeSessionEvent(data)
			if err != nil {
				t.Fatal(err)
			}
			switch variant {
			case "private":
				adk.EnsureMessageID(e.Message)
				e.Message.Extra["deerflow_responses_output"] = "provider-private"
			case "orphan tool":
				e.Message = schema.ToolMessage("orphan", "unknown")
			}
			data, err = sqlite.EncodeSessionEvent(e)
			if err != nil {
				t.Fatal(err)
			}
			if variant == "corrupt" {
				data = []byte("invalid")
			}
			if _, err = s.Store.db.Exec("UPDATE eino_session_events SET payload=? WHERE event_id=?", data, e.EventID); err != nil {
				t.Fatal(err)
			}
			if _, err = s.MigrateConversationToADK(ctx, "owner", x.ID, state.HeadEventID); err == nil {
				t.Fatal("unsafe import")
			}
			if engineOwner(t, s.Store, x.ID).Engine != EngineEino || engineRowCount(t, s.Store, "SELECT COUNT(*) FROM sessions") != 0 {
				t.Fatal("partial import")
			}
		})
	}
}

func TestRollbackConversationImportRacingAdmission(t *testing.T) {
	ctx, native, s, x := branchFixture(t)
	branchTurn(t, ctx, native, s, x, "first")
	before, err := s.ConversationTurns(ctx, "owner", x.ID)
	if err != nil {
		t.Fatal(err)
	}
	enableADK(t, s.Store)
	state, err := s.MigrateConversationToADK(ctx, "owner", x.ID, before.HeadEventID)
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	accepted, rolled := make(chan error, 1), make(chan error, 1)
	req := harness.RunRequest{Session: x, RunID: NewID(), InputID: NewID(), Input: []harness.Content{{Type: "text", Text: "never lose"}}}
	go func() { <-start; accepted <- s.Store.BeginRun(ctx, req) }()
	go func() { <-start; rolled <- s.RollbackConversationImport(ctx, "owner", x.ID, state.HeadEventID) }()
	close(start)
	if err = <-accepted; err != nil {
		t.Fatal(err)
	}
	err = <-rolled
	if err != nil && !errors.Is(err, harness.ErrBusy) {
		t.Fatal(err)
	}
	want := EngineEino
	if err != nil {
		want = EngineADK
	}
	run, err := s.Store.RunEngine(ctx, req.RunID)
	if err != nil || run != engineOwner(t, s.Store, x.ID) || run.Engine != want {
		t.Fatal("split ownership", run, err)
	}
	if engineRowCount(t, s.Store, "SELECT COUNT(*) FROM harness_inputs WHERE id=? AND run_id=?", req.InputID, req.RunID) != 1 {
		t.Fatal("lost new input")
	}
}

func TestMigrateConversationToADKAssetOwnership(t *testing.T) {
	ctx, native, s, x := branchFixture(t)
	svc := enableADK(t, s.Store)
	branchTurn(t, ctx, native, s, x, "first")
	state, err := s.ConversationTurns(ctx, "owner", x.ID)
	if err != nil {
		t.Fatal(err)
	}
	var data []byte
	if err = s.Store.db.QueryRow("SELECT payload FROM eino_session_events WHERE kind='message' ORDER BY seq LIMIT 1").Scan(&data); err != nil {
		t.Fatal(err)
	}
	event, err := sqlite.DecodeSessionEvent(data)
	if err != nil {
		t.Fatal(err)
	}
	ref := harness.AssetRef{ID: "image", SessionID: x.ID, Kind: harness.AssetImage, MimeType: "image/png", Name: "test.png", SHA256: strings.Repeat("a", 64), Size: 10}
	metadata, _ := json.Marshal(ref)
	if _, err = s.Store.db.Exec("CREATE TABLE harness_assets (id TEXT, session_id TEXT,metadata BLOB)"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Store.db.Exec("INSERT INTO harness_assets VALUES(?,?,?)", ref.ID, ref.SessionID, metadata); err != nil {
		t.Fatal(err)
	}
	uri := "https://example.invalid/not-the-original"
	event.Message.UserInputMultiContent = []schema.MessageInputPart{{Type: schema.ChatMessagePartTypeImageURL,
		Image: &schema.MessageInputImage{MessagePartCommon: schema.MessagePartCommon{URL: &uri, MIMEType: ref.MimeType}},
		Extra: map[string]any{"deerflow_asset_ref": string(metadata)}}}
	write := func() {
		data, err := sqlite.EncodeSessionEvent(event)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = s.Store.db.Exec("UPDATE eino_session_events SET payload=? WHERE event_id=?", data, event.EventID); err != nil {
			t.Fatal(err)
		}
	}
	write()
	if _, err = s.MigrateConversationToADK(ctx, "owner", x.ID, state.HeadEventID); !errors.Is(err, harness.ErrPermissionDenied) {
		t.Fatal("unbound media accepted", err)
	}
	uri = harness.AssetURI(ref)
	write()
	if _, err = s.MigrateConversationToADK(ctx, "owner", x.ID, state.HeadEventID); err != nil {
		t.Fatal(err)
	}
	file := nativeHistory(t, svc, engineOwner(t, s.Store, x.ID)).Events().At(0).Content.Parts[0].FileData
	if file == nil || file.FileURI != uri || file.DisplayName != string(metadata) {
		t.Fatal("normalized media reference lost")
	}
}

func TestMigrateConversationToADKAfterRewind(t *testing.T) {
	ctx, native, s, x := branchFixture(t)
	branchTurn(t, ctx, native, s, x, "keep")
	branchTurn(t, ctx, native, s, x, "hide")
	initial, err := s.ConversationTurns(ctx, "owner", x.ID)
	if err != nil {
		t.Fatal(err)
	}
	state, err := s.BranchConversation(ctx, "owner", ConversationBranchRequest{SessionID: x.ID, ExpectedHeadEventID: initial.HeadEventID, TargetEventID: initial.Turns[0].EventID, OperationID: "rewind"}, true)
	if err != nil {
		t.Fatal(err)
	}
	svc := enableADK(t, s.Store)
	if _, err = s.MigrateConversationToADK(ctx, "owner", x.ID, state.HeadEventID); err != nil {
		t.Fatal(err)
	}
	history := nativeHistory(t, svc, engineOwner(t, s.Store, x.ID)).Events()
	if history.Len() != 2 || history.At(0).Content.Parts[0].Text != "keep" {
		t.Fatal("inactive branch resurrected")
	}
}

func TestMigrateConversationToADKReplaysEditsWithoutRequestMetadata(t *testing.T) {
	ctx, native, s, x := branchFixture(t)
	branchTurn(t, ctx, native, s, x, "visible")
	var data []byte
	if err := s.Store.db.QueryRow("SELECT payload FROM eino_session_events WHERE kind='message' ORDER BY seq LIMIT 1").Scan(&data); err != nil {
		t.Fatal(err)
	}
	original, err := sqlite.DecodeSessionEvent(data)
	if err != nil {
		t.Fatal(err)
	}
	messageID := adk.GetMessageID(original.Message)
	if messageID == "" {
		t.Fatal("missing Eino message identity")
	}
	edited := schema.UserMessage("edited")
	edited.Extra = map[string]any{"openai-request-id": "correlation-only"}
	inserted := schema.UserMessage("removed")
	adk.EnsureMessageID(inserted)
	events := []*adk.SessionEvent[*schema.Message]{
		{EventID: NewID(), Kind: adk.SessionEventMessageUpdated, MessageUpdated: &adk.MessageUpdatedEvent[*schema.Message]{MessageID: messageID, Message: edited}},
		{EventID: NewID(), Kind: adk.SessionEventMessageInserted, MessageInserted: &adk.MessageInsertedEvent[*schema.Message]{BeforeMessageID: messageID, Message: inserted}},
		{EventID: NewID(), Kind: adk.SessionEventMessagesDeleted, MessagesDeleted: &adk.MessagesDeletedEvent{MessageIDs: []string{adk.GetMessageID(inserted)}}},
	}
	if err = native.AppendEvents(ctx, x.ID, events); err != nil {
		t.Fatal(err)
	}
	svc := enableADK(t, s.Store)
	if _, err = s.MigrateConversationToADK(ctx, "owner", x.ID, events[2].EventID); err != nil {
		t.Fatal(err)
	}
	history := nativeHistory(t, svc, engineOwner(t, s.Store, x.ID)).Events()
	if history.Len() != 2 || history.At(0).Content.Parts[0].Text != "edited" {
		t.Fatal("wrong edit projection")
	}
	if engineRowCount(t, s.Store, "SELECT COUNT(*) FROM events WHERE instr(content,'correlation-only')>0") != 0 {
		t.Fatal("request ID leaked")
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
