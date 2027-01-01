package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/sessiondb"
	hr "github.com/omengye/deerflow-acp/go-harness/internal/runtime"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
	"google.golang.org/adk/v2/session"
)

// SQL snapshots from the two-session 84717323 fixture. No legacy message
// decoder or agent implementation is part of the current dependency graph.
//
//go:embed testdata/legacy.sql
var legacyRows string

//go:embed testdata/upgraded.sql
var upgradedRows string

const selected = "WP7ZGXCQ6O77BVDDZIL7OHJWRT"
const other = "53FWKGI3TXJQWZTASXOZFXNNAF"
const previousRun = "NIPWB6T5WROIRKVPZ2UL6U4NDC"

// Run the exact same command contract against the released converter when
// supplied. Standalone builds use a child process serving captured snapshots.
// The fixture can only replay this one known pair of databases.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "-db" && os.Getenv("DEERFLOW_TEST_SNAPSHOT_PAIR") == "1" {
		if err := serveSnapshotPair(os.Args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	os.Exit(m.Run())
}

func serveSnapshotPair(args []string) error {
	if (len(args) != 6 && len(args) != 7) || args[2] != "-out" || args[4] != "-session" || args[5] != selected || len(args) == 7 && args[6] != "-rollback" {
		return errors.New("unexpected session or converter arguments")
	}
	ctx := context.Background()
	before, err := inspect(ctx, args[1])
	if err != nil {
		return err
	}
	rollback := len(args) == 7
	if rollback != (before.RollbackCandidates == 1) {
		return errors.New("session #1: fixture cannot be rolled back")
	}
	if err = os.Mkdir(args[3], 0700); err != nil {
		return err
	}
	path := filepath.Join(args[3], "harness.db")
	if err = backup(ctx, args[1], path); err != nil {
		return err
	}
	db, err := sqlite.Open(path)
	if err != nil {
		return err
	}
	defer db.Close()
	store, err := hr.NewStore(ctx, db.DB())
	if err != nil {
		return err
	}
	if _, err = sessiondb.New(db.DB()); err != nil {
		return err
	}
	data := upgradedRows
	if rollback {
		data = "UPDATE harness_session_engines SET active=0 WHERE generation=2; UPDATE harness_session_engines SET active=1 WHERE generation=1; UPDATE harness_adk_imports SET reverted=1;"
	}
	if _, err = db.DB().Exec(data); err != nil {
		return err
	}
	report, err := store.InspectEngineMigration(ctx)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(report)
}

func testConverter(t *testing.T, dir string) string {
	t.Helper()
	if exe := os.Getenv("DEERFLOW_MIGRATION_CONVERTER"); exe != "" {
		return exe
	}
	t.Setenv("DEERFLOW_TEST_SNAPSHOT_PAIR", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.Open(exe)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	path := filepath.Join(dir, "converter fixture"+filepath.Ext(exe))
	dst, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(dst, src)
	if err = errors.Join(err, dst.Close()); err != nil {
		t.Fatal(err)
	}
	return path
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
	if _, err = hr.NewStore(ctx, native.DB()); err != nil {
		t.Fatal(err)
	}
	converter := testConverter(t, root)
	// The entire authenticated fixture lives in the WAL until the source
	// connection closes. A plain copy of the main file cannot pass this test.
	if _, err = native.DB().Exec(legacyRows); err != nil {
		t.Fatal(err)
	}
	invoke := func(args []string, out io.Writer) error {
		var diagnostics bytes.Buffer
		err := run(ctx, append([]string{"-converter", converter}, args...), out, &diagnostics)
		if err != nil {
			return fmt.Errorf("%w (%s)", err, diagnostics.String())
		}
		return nil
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
	for _, more := range [][]string{{"-session", "absent"}, {"-session", selected}, {"-rollback"}} {
		dest := filepath.Join(root, "rejected")
		if err = invoke(append([]string{"-db", src, "-out", dest, "-session", selected}, more...), io.Discard); err == nil {
			t.Fatal("invalid conversion accepted")
		}
		if _, err = os.Stat(dest); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("partial snapshot published", err)
		}
	}
	migrate := func(db, dest string, flags ...string) hr.EngineMigrationReport {
		t.Helper()
		var out bytes.Buffer
		if err = invoke(append([]string{"-db", db, "-out", dest, "-session", selected}, flags...), &out); err != nil {
			t.Fatal(err)
		}
		var report hr.EngineMigrationReport
		if json.Unmarshal(out.Bytes(), &report) != nil || strings.Contains(out.String(), "private") || strings.Contains(out.String(), selected) || report.InvalidBindings != 0 {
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
	initial, err := inspect(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	actual, err := inspect(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	falseReport := actual
	falseReport.LegacyRuns++
	if _, err = verify(ctx, upgraded, initial, falseReport, []string{selected}, false); err == nil {
		t.Fatal("converter output differed from the reported inventory")
	}
	if _, err = verify(ctx, upgraded, initial, actual, []string{other}, false); err == nil {
		t.Fatal("converted the wrong session without detecting it")
	}
	if err = invoke([]string{"-db", src, "-out", upgraded, "-session", other}, io.Discard); err == nil || !bytes.Equal(before, read(target)) {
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
	b, err := store.SessionEngine(ctx, selected)
	if err != nil || b.Engine != hr.EngineADK {
		t.Fatal(b, err)
	}
	previous, err := store.RunEngine(ctx, previousRun)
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

func TestOfflineConverterRequiresLocalExecutable(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, path := range []string{self, dir, filepath.Join(dir, "absent"), "deerflow-engine-converter", "../converter", "//server/share/converter"} {
		if _, err := converterPath(path); err == nil {
			t.Fatalf("accepted invalid converter path %q", path)
		}
	}
}
