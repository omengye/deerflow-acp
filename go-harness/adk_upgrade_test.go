package deerflow

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/sessiondb"
	"github.com/omengye/deerflow-acp/go-harness/internal/modelstreamtest"
	hr "github.com/omengye/deerflow-acp/go-harness/internal/runtime"
	"github.com/omengye/deerflow-acp/go-harness/internal/runtimepaths"
	"github.com/omengye/deerflow-acp/go-harness/internal/session"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
)

//go:embed cmd/deerflow-engine-migrate/testdata/legacy.sql
var sdkLegacyRows string

//go:embed cmd/deerflow-engine-migrate/testdata/upgraded.sql
var sdkFirstImport string

// The converter CLI fixture only imports the nonempty session. These rows
// were captured after the 84717323 converter imported both original sessions.
const sdkRemainingImport = `
UPDATE harness_conversation_turns SET native_sequence=2 WHERE session_id='WP7ZGXCQ6O77BVDDZIL7OHJWRT';
UPDATE harness_session_engines SET active=0 WHERE session_id='53FWKGI3TXJQWZTASXOZFXNNAF' AND generation=1;
INSERT INTO harness_session_engines(session_id,generation,engine,app_name,user_id,native_session_id,active)
 VALUES('53FWKGI3TXJQWZTASXOZFXNNAF',2,'adk','deerflow','5LWG6F6GNVOOW5XMRBPRJWNNMO','53FWKGI3TXJQWZTASXOZFXNNAF-g2',1);
INSERT INTO harness_adk_imports(session_id,generation,source_head,native_count,native_head,snapshot_digest,reverted)
 VALUES('53FWKGI3TXJQWZTASXOZFXNNAF',2,'',0,'','b6265ee322820782274a4db95bc05618eaac42613c0b5a97c1de748e25767090',0);
INSERT INTO sessions(app_name,user_id,id,state,create_time,update_time)
 VALUES('deerflow','5LWG6F6GNVOOW5XMRBPRJWNNMO','53FWKGI3TXJQWZTASXOZFXNNAF-g2','{}','2027-01-01 15:05:06.360565 +0800 +08','2027-01-01 15:05:06.360565 +0800 +08');`

func TestSDKOpenADKUpgrade(t *testing.T) {
	ctx := t.Context()
	var calls atomic.Int32
	model := httptest.NewServer(modelstreamtest.RequireStreaming(t, func(w http.ResponseWriter, r *http.Request) {
		req, err := io.ReadAll(r.Body)
		n := calls.Add(1)
		if err != nil || n > 2 || !bytes.Contains(req, []byte(fmt.Sprintf("follow-up %d", n))) {
			t.Error("unexpected model call after upgrade")
		}
		for _, text := range []string{"private question", "private answer"} {
			if bytes.Count(req, []byte(text)) != 2-int(n) {
				t.Error("lost, duplicated or cross-session history in model input")
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"reply\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer model.Close()
	cfg := Config{DataDir: t.TempDir(), Provider: "openai", Model: "model", BaseURL: model.URL + "/v1", APIKey: "fixture"}
	cwd, err := session.NormalizeWorkspace(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := runtimepaths.Database(cfg.DataDir)
	seedSDKUpgrade(t, cfg, cwd, path)
	if calls.Load() != 0 {
		t.Fatal("rejected database dispatched a model request")
	}

	const importedHead = "7b47e810-4480-4314-aa0d-e7640f85cb92"
	heads := []string{"adk/2/" + importedHead, "adk/2/"}
	for pass := range 2 {
		c, err := Open(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		report, err := c.InspectEngineMigration(ctx)
		if err != nil || report.InvalidBindings != 0 || report.ADKSessions != 2 || report.ImportedSessions != 2 ||
			report.EinoSessions != 0 || report.LegacyRuns != 1 || report.RollbackCandidates != 2-2*pass || !report.CanRetireEino {
			t.Fatalf("pass %d inventory=%+v err=%v", pass, report, err)
		}
		for i, id := range []string{"WP7ZGXCQ6O77BVDDZIL7OHJWRT", "53FWKGI3TXJQWZTASXOZFXNNAF"} {
			var original []harness.RunEvent
			x, err := c.LoadSession(ctx, id, cwd, true, func(_ context.Context, e harness.RunEvent) error {
				if e.SessionID != id {
					t.Error("wrong session in replay")
				}
				if e.RunID == "NIPWB6T5WROIRKVPZ2UL6U4NDC" {
					original = append(original, e)
				}
				return nil
			})
			if err != nil || x.ID != id {
				t.Fatalf("load session %d: %v", i, err)
			}
			if i == 0 {
				if len(original) != 2 || original[0].Kind != "user_message" || len(original[0].Content) != 1 ||
					original[0].Content[0].Text != "private question" || original[1].Kind != "text_delta" || original[1].Text != "private answer" {
					t.Fatal("original SDK event sequence changed")
				}
			} else if len(original) != 0 {
				t.Fatal("original run replayed to another session")
			}
			if got, err := c.ConversationHead(ctx, id); err != nil || got != heads[i] {
				t.Fatalf("pass %d session %d: wrong conversation head, err=%v", pass, i, err)
			}
			if pass == 0 {
				result, err := c.Run(ctx, id, []harness.Content{{Type: "text", Text: fmt.Sprintf("follow-up %d", i+1)}}, nil, nil)
				if err != nil || result.StopReason != "end_turn" {
					t.Fatalf("continue session %d: %s %v", i, result.StopReason, err)
				}
				next, err := c.ConversationHead(ctx, id)
				if err != nil || !strings.HasPrefix(next, "adk/2/") || next == heads[i] || next == "adk/2/" {
					t.Fatal("new turn did not advance the imported generation", err)
				}
				heads[i] = next
			} else if i == 0 {
				req := hr.ConversationBranchRequest{SessionID: id, OperationID: "fork-import", ExpectedHeadEventID: heads[i], TargetEventID: importedHead}
				fork, err := c.service.BranchConversation(ctx, c.owner, req, false)
				if err != nil || fork.SessionID == id || fork.HeadEventID != "adk/1/"+importedHead || len(fork.Turns) != 1 {
					t.Fatal("could not fork the imported turn", err)
				}
				if _, err = c.service.DeleteSession(ctx, fork.SessionID); err != nil {
					t.Fatal(err)
				}
				req.OperationID = "rewind-import"
				state, err := c.service.BranchConversation(ctx, c.owner, req, true)
				if err != nil || state.SessionID != id || state.HeadEventID != "adk/3/"+importedHead || len(state.Turns) != 1 {
					t.Fatal("could not rewind to the imported turn", err)
				}
			}
			if err = c.CloseSession(ctx, id); err != nil {
				t.Fatal(err)
			}
		}
		if err = c.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if err = hr.CheckADKUpgrade(ctx, path); err != nil {
		t.Fatal("fork, deletion or rewind invalidated the import", err)
	}
	if calls.Load() != 2 {
		t.Fatal("unexpected model requests during upgrade or restart")
	}
}

func seedSDKUpgrade(t *testing.T, cfg Config, cwd, path string) {
	t.Helper()
	ctx := t.Context()
	db, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	initHost := func() {
		t.Helper()
		if _, err := hr.NewStore(ctx, db.DB()); err != nil {
			t.Fatal(err)
		}
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.DB().ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	read := func(name string) []byte {
		t.Helper()
		data, err := os.ReadFile(name)
		if err != nil || len(data) == 0 {
			t.Fatal("expected seeded database and WAL", err)
		}
		return data
	}
	reject := func(stage string) {
		t.Helper()
		// Keep the writer connection open. The preflight must inspect the
		// live WAL without checkpointing it or publishing the handover.
		before, wal := read(path), read(path+"-wal")
		c, err := Open(ctx, cfg)
		if c != nil {
			_ = c.Close()
			t.Fatalf("%s: opened incomplete database", stage)
		}
		if !errors.Is(err, hr.ErrADKUpgradeRequired) || strings.Contains(err.Error(), "private") {
			t.Fatalf("%s: missing safe upgrade diagnostic", stage)
		}
		if !bytes.Equal(before, read(path)) || !bytes.Equal(wal, read(path+"-wal")) {
			t.Fatalf("%s: SDK wrote the database or WAL on rejection", stage)
		}
	}
	initHost()
	exec(sdkLegacyRows)
	exec("UPDATE harness_sessions SET cwd=?", cwd)
	reject("legacy")
	initHost()
	if _, err = sessiondb.New(db.DB()); err != nil {
		t.Fatal(err)
	}
	exec(sdkFirstImport)
	reject("partial import")
	exec(sdkRemainingImport)
	exec("UPDATE harness_adk_imports SET source_head='stale' WHERE native_count=2")
	reject("changed source")
	exec("UPDATE harness_adk_imports SET source_head=native_head WHERE native_count=2")
	exec("CREATE TEMP TABLE original_history AS SELECT * FROM eino_session_events; DELETE FROM eino_session_events")
	reject("lost source history")
	exec("INSERT INTO eino_session_events SELECT * FROM original_history")
	exec("CREATE TEMP TABLE imported_events AS SELECT * FROM events; DELETE FROM events WHERE author='user'")
	reject("truncated native prefix")
	exec("INSERT INTO events SELECT * FROM imported_events WHERE author='user'; DELETE FROM events WHERE author='lead'")
	reject("missing native head")
	exec("INSERT INTO events SELECT * FROM imported_events WHERE author='lead'")
	// Place the fixture before any test clock so new ADK turns append
	// after the imported prefix on machines predating the recording.
	exec("UPDATE events SET timestamp='2020'||substr(timestamp,5)")
}
