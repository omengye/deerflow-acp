package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/internal/runtime"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
)

func TestInspectRequiresExistingDatabase(t *testing.T) {
	parent := t.TempDir()
	path := filepath.Join(parent, "absent", "db.sqlite")
	for _, args := range [][]string{nil, {"-db", path}, {"-db", parent}, {"-db", path, "-require", "invalid"}, {"-db", path, "positional"}} {
		if err := run(t.Context(), args, io.Discard, io.Discard); err == nil {
			t.Fatal("unexpected success", args)
		}
	}
	if _, err := os.Stat(filepath.Dir(path)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("created database directory", err)
	}
}

func TestInspectLegacyDatabaseReadOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "旧库 #1.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`CREATE TABLE harness_sessions(id TEXT PRIMARY KEY);
        CREATE TABLE harness_runs(id TEXT PRIMARY KEY,session_id TEXT,status TEXT);
        INSERT INTO harness_sessions VALUES('never-output-private-id');
        INSERT INTO harness_runs VALUES('old','never-output-private-id','waiting_input');`); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, gate := range []string{"", "eino-only", "adk-only"} {
		var data bytes.Buffer
		err = run(t.Context(), []string{"-db", path, "-require", gate}, &data, io.Discard)
		if (err != nil) != (gate == "adk-only") {
			t.Fatalf("gate %q: %v", gate, err)
		}
		var report runtime.EngineMigrationReport
		if json.Unmarshal(data.Bytes(), &report) != nil || report.EinoSessions != 1 || report.OpenLegacyRuns != 1 || report.BindingVersion != 0 || strings.Contains(data.String(), "never-output-private-id") {
			t.Fatalf("unexpected inventory: %s", data.String())
		}
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("legacy database changed", err)
	}
	ro, err := sqlite.OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	if _, err = ro.Exec("CREATE TABLE should_not_write(id TEXT)"); err == nil {
		t.Fatal("writable handle")
	}
}
