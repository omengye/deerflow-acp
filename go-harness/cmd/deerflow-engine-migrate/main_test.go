package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/sessiondb"
	hr "github.com/omengye/deerflow-acp/go-harness/internal/runtime"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
	"google.golang.org/adk/v2/session"
)

type oldAgent struct{}

func (oldAgent) Name(context.Context) string        { return "fixture" }
func (oldAgent) Description(context.Context) string { return "legacy snapshot" }
func (oldAgent) Run(context.Context, *adk.AgentInput, ...adk.AgentRunOption) *adk.AsyncIterator[*adk.AgentEvent] {
	it, gen := adk.NewAsyncIteratorPair[*adk.AgentEvent]()
	go func() {
		defer gen.Close()
		gen.Send(&adk.AgentEvent{AgentName: "fixture", Output: &adk.AgentOutput{MessageOutput: &adk.MessageVariant{Message: schema.AssistantMessage("private answer", nil), Role: schema.Assistant}}})
	}()
	return it
}

func TestOfflineSnapshotUpgradeAndRollback(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	src := filepath.Join(root, "旧库 #1.db")
	native, err := sqlite.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer native.Close()
	s, err := hr.NewStore(ctx, native.DB())
	if err != nil {
		t.Fatal(err)
	}
	x, err := s.CreateSession(ctx, root, "model")
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.CreateSession(ctx, root, "model")
	if err != nil {
		t.Fatal(err)
	}
	req := harness.RunRequest{Session: x, RunID: hr.NewID(), InputID: hr.NewID(), Input: []harness.Content{{Type: "text", Text: "private question"}}}
	if err = s.BeginRun(ctx, req); err != nil {
		t.Fatal(err)
	}
	it := adk.NewRunner(ctx, adk.RunnerConfig{Agent: oldAgent{}, SessionID: x.ID, SessionStore: native}).Query(ctx, "private question")
	for {
		e, ok := it.Next()
		if !ok {
			break
		}
		if e.Err != nil {
			t.Fatal(e.Err)
		}
	}
	if _, err = s.Append(ctx, harness.RunEvent{SessionID: x.ID, RunID: req.RunID, Kind: "text_delta", Text: "private answer"}); err != nil {
		t.Fatal(err)
	}
	if err = s.Finish(ctx, req.RunID, "end_turn", nil); err != nil {
		t.Fatal(err)
	}
	// Leave the legacy schema and its latest writes in the WAL.
	if _, err = native.DB().Exec("DROP TRIGGER harness_bind_run_engine; DROP TABLE harness_adk_imports; DROP TABLE harness_run_engines; DROP TABLE harness_session_engines; DELETE FROM harness_node_meta WHERE key='session_engines_version'"); err != nil {
		t.Fatal(err)
	}
	read := func(path string) []byte {
		t.Helper()
		b, e := os.ReadFile(path)
		if e != nil {
			t.Fatal(e)
		}
		return b
	}
	pre, wal := read(src), read(src+"-wal")
	if len(wal) == 0 {
		t.Fatal("missing fixture WAL")
	}
	for _, more := range [][]string{{"-session", "absent"}, {"-session", x.ID}, {"-rollback"}} {
		dest := filepath.Join(root, "rejected")
		if err = run(ctx, append([]string{"-db", src, "-out", dest, "-session", x.ID}, more...), io.Discard, io.Discard); err == nil {
			t.Fatal("invalid conversion accepted")
		}
		if _, err = os.Stat(dest); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("partial snapshot published", err)
		}
	}
	migrate := func(db, dest string, flags ...string) hr.EngineMigrationReport {
		t.Helper()
		var out bytes.Buffer
		if err = run(ctx, append([]string{"-db", db, "-out", dest, "-session", x.ID}, flags...), &out, io.Discard); err != nil {
			t.Fatal(err)
		}
		var report hr.EngineMigrationReport
		if json.Unmarshal(out.Bytes(), &report) != nil || strings.Contains(out.String(), "private") || strings.Contains(out.String(), x.ID) || report.InvalidBindings != 0 {
			t.Fatalf("invalid inventory %s", out.String())
		}
		return report
	}
	upgraded := filepath.Join(root, "升级 #2")
	if r := migrate(src, upgraded); r.ImportedSessions != 1 || r.RollbackCandidates != 1 || r.ADKSessions != 1 || r.EinoSessions != 1 || r.LegacyRuns != 1 {
		t.Fatal(r)
	}
	if !bytes.Equal(pre, read(src)) || !bytes.Equal(wal, read(src+"-wal")) {
		t.Fatal("source changed")
	}
	target := filepath.Join(upgraded, "harness.db")
	before := read(target)
	if err = run(ctx, []string{"-db", src, "-out", upgraded, "-session", other.ID}, io.Discard, io.Discard); err == nil || !bytes.Equal(before, read(target)) {
		t.Fatal("overwrote existing snapshot")
	}
	if r := migrate(target, filepath.Join(root, "undo"), "-rollback"); r.ADKSessions != 0 || r.RevertedImports != 1 || r.EinoSessions != 2 || r.LegacyRuns != 1 {
		t.Fatal(r)
	}
	if !bytes.Equal(before, read(target)) {
		t.Fatal("rollback changed source")
	}
	check, err := sqlite.Open(target)
	if err != nil {
		t.Fatal(err)
	}
	defer check.Close()
	store, err := hr.NewStore(ctx, check.DB())
	if err != nil {
		t.Fatal(err)
	}
	b, err := store.SessionEngine(ctx, x.ID)
	if err != nil || b.Engine != hr.EngineADK {
		t.Fatal(b, err)
	}
	previous, err := store.RunEngine(ctx, req.RunID)
	if err != nil || previous.Engine != hr.EngineEino {
		t.Fatal(previous, err)
	}
	svc, err := sessiondb.New(check.DB())
	if err != nil {
		t.Fatal(err)
	}
	got, err := svc.Get(ctx, &session.GetRequest{AppName: b.AppName, UserID: b.UserID, SessionID: b.NativeSessionID})
	if err != nil || got.Session.Events().Len() != 2 {
		t.Fatal("missing ADK history", err)
	}
	for i, want := range []string{"private question", "private answer"} {
		if got.Session.Events().At(i).Content.Parts[0].Text != want {
			t.Fatal("lost original message")
		}
	}
}

func TestOfflineSnapshotRequiresExplicitSelection(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "missing")
	dest := filepath.Join(root, "output")
	for _, args := range [][]string{nil, {"-db", src, "-out", dest}, {"-db", src, "-out", dest, "-session", "unknown"}, {"-db", src, "-out", dest, "-session", " "}} {
		if err := run(t.Context(), args, io.Discard, io.Discard); err == nil {
			t.Fatal("missing input accepted")
		}
		for _, p := range []string{src, dest} {
			if _, e := os.Stat(p); !errors.Is(e, os.ErrNotExist) {
				t.Fatal("unexpected file", e)
			}
		}
	}
}
