package runtime

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
)

func TestCheckADKUpgradeDoesNotCreateOrMigrate(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "empty.db")
	for _, db := range []string{":memory:", path} {
		if err := CheckADKUpgrade(ctx, db); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("preflight created a database: %v", err)
	}
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := CheckADKUpgrade(ctx, path); err != nil {
		t.Fatal(err)
	}
	native, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer native.Close()
	db := native.DB()
	if _, err = db.ExecContext(ctx, "CREATE TABLE harness_sessions(id TEXT PRIMARY KEY); INSERT INTO harness_sessions VALUES('old')"); err != nil {
		t.Fatal(err)
	}
	if err = CheckADKUpgrade(ctx, path); !errors.Is(err, ErrADKUpgradeRequired) {
		t.Fatal("legacy database admitted", err)
	}
	var changed bool
	if err = db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE name IN ('harness_node_meta','harness_session_engines','sessions'))").Scan(&changed); err != nil || changed {
		t.Fatal("preflight migrated the database", err)
	}
}

func TestCheckADKUpgradeAllowsUnusedSkillRegistryOnly(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "settings.db")
	native, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer native.Close()
	db := native.DB()
	if _, err = db.ExecContext(ctx, "CREATE TABLE configured_skills(name TEXT); INSERT INTO configured_skills VALUES('fixture')"); err != nil {
		t.Fatal(err)
	}
	if err = CheckADKUpgrade(ctx, path); err != nil {
		t.Fatal(err)
	}
	var count int
	if err = db.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_master WHERE name IN ('harness_node_meta','harness_sessions','harness_session_engines')").Scan(&count); err != nil || count != 0 {
		t.Fatal("preflight modified settings database", count, err)
	}
	if err = ActivateADKOnly(ctx, db); !errors.Is(err, ErrADKUpgradeRequired) {
		t.Fatal("incomplete schema activated", err)
	}
	if _, err = NewStore(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err = ActivateADKOnly(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err = db.QueryRowContext(ctx, "SELECT COUNT(*) FROM configured_skills").Scan(&count); err != nil || count != 1 {
		t.Fatal("skill settings lost", count, err)
	}
}

func TestCheckADKUpgradeRejectsOrphanState(t *testing.T) {
	for name, stmt := range map[string]string{
		"history":    "INSERT INTO eino_session_events(session_id,event_id,kind,payload) VALUES('old','one','message','{}')",
		"checkpoint": "INSERT INTO eino_checkpoints VALUES('cp','opaque','now')",
		"task":       "INSERT INTO eino_background_tasks(id,executor_key,status,version,payload) VALUES('id','old','waiting_input',1,'{}')",
		"run":        "CREATE TABLE harness_runs(id TEXT); INSERT INTO harness_runs VALUES('old')",
		"mixed case": "CREATE TABLE Harness_Sessions(id TEXT); INSERT INTO harness_sessions VALUES('old')",
		"binding":    "CREATE TABLE harness_run_engines(run_id TEXT)",
		"future":     "INSERT INTO eino_schema_migrations(version) VALUES(99)",
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "state.db")
			native, err := sqlite.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer native.Close()
			if _, err = native.DB().ExecContext(ctx, stmt); err != nil {
				t.Fatal(err)
			}
			if err = CheckADKUpgrade(ctx, path); !errors.Is(err, ErrADKUpgradeRequired) {
				t.Fatal("admitted partial legacy state", err)
			}
		})
	}
}

func TestActivateADKOnlyRejectsUnboundHistoryAfterPreflight(t *testing.T) {
	ctx := t.Context()
	s, path := upgradeFixture(t)
	if err := CheckADKUpgrade(ctx, path); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, "INSERT INTO eino_session_events(session_id,event_id,kind,payload) VALUES('unbound','one','message','{}')"); err != nil {
		t.Fatal(err)
	}
	if err := ActivateADKOnly(ctx, s.db); !errors.Is(err, ErrADKUpgradeRequired) {
		t.Fatal("unowned history ignored after preflight", err)
	}
}

func upgradeFixture(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state.db")
	native, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := native.Close(); err != nil {
			t.Error(err)
		}
	})
	store, err := NewStore(t.Context(), native.DB())
	if err != nil {
		t.Fatal(err)
	}
	return store, path
}

func TestActivateADKOnlyRechecksOwnership(t *testing.T) {
	ctx := t.Context()
	s, path := upgradeFixture(t)
	if err := CheckADKUpgrade(ctx, path); err != nil {
		t.Fatal(err)
	}
	// An old writer admitted a session after the (valid) read-only check.
	if _, err := s.CreateSession(ctx, "cwd", "model"); err != nil {
		t.Fatal(err)
	}
	if err := ActivateADKOnly(ctx, s.db); !errors.Is(err, ErrADKUpgradeRequired) {
		t.Fatalf("unconverted idle session admitted: %v", err)
	}
	if err := CheckADKUpgrade(ctx, path); !errors.Is(err, ErrADKUpgradeRequired) {
		t.Fatalf("unconverted session missed at preflight: %v", err)
	}
	if n := engineRowCount(t, s, "SELECT count(*) FROM harness_node_meta WHERE key='adk_only_version'"); n != 0 {
		t.Fatal("handover marker persisted after refusal")
	}
}

func TestActivateADKOnlyResumesItsOwnWork(t *testing.T) {
	ctx := t.Context()
	s, path := upgradeFixture(t)
	enableADK(t, s)
	x, err := s.CreateSession(ctx, "cwd", "model")
	if err != nil {
		t.Fatal(err)
	}
	run := engineRun(t, s, x)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := s.db.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	approval := `INSERT INTO harness_approvals(id,session_id,run_id,intent,decision,updated_at) VALUES('ask',?,?,'{}','pending','now')`
	exec(approval, x.ID, run)
	if err = ActivateADKOnly(ctx, s.db); !errors.Is(err, ErrADKUpgradeRequired) {
		t.Fatalf("first admission ignored the retirement gate: %v", err)
	}
	exec("DELETE FROM harness_approvals")
	if err = ActivateADKOnly(ctx, s.db); err != nil {
		t.Fatal(err)
	}
	exec(approval, x.ID, run)
	exec("INSERT INTO eino_background_tasks(id,executor_key,status,version,payload) VALUES(?,'fixture','waiting_input',1,'{}')", run)
	exec("INSERT INTO harness_tool_receipts(run_id,tool_call_id,session_id,state,version,receipt) VALUES(?,'task',?,'started',1,'{}')", run, x.ID)
	for range 2 {
		if err = CheckADKUpgrade(ctx, path); err != nil {
			t.Fatal("restart preflight blocked ADK work", err)
		}
		if err = ActivateADKOnly(ctx, s.db); err != nil {
			t.Fatal("restart blocked ADK work", err)
		}
	}
	if n := engineRowCount(t, s, "SELECT COUNT(*) FROM harness_approvals WHERE decision='pending'"); n != 1 {
		t.Fatalf("changed approvals: %d", n)
	}
	exec("DELETE FROM harness_run_engines WHERE run_id=?", run)
	if err = ActivateADKOnly(ctx, s.db); !errors.Is(err, ErrADKUpgradeRequired) {
		t.Fatalf("missing run binding on restart: %v", err)
	}
}

func TestActivateADKOnlyInvalidRestart(t *testing.T) {
	for name, stmt := range map[string]string{
		"future":  "UPDATE harness_node_meta SET value='2' WHERE key='adk_only_version'",
		"empty":   "UPDATE harness_node_meta SET value='' WHERE key='adk_only_version'",
		"trigger": "DROP TRIGGER harness_bind_run_engine",
		"missing": "DROP TABLE harness_tool_receipts",
		"legacy":  "",
	} {
		t.Run(name, func(t *testing.T) {
			s, path := upgradeFixture(t)
			ctx := t.Context()
			if err := ActivateADKOnly(ctx, s.db); err != nil {
				t.Fatal(err)
			}
			if stmt == "" {
				if _, err := s.CreateSession(ctx, "cwd", "model"); err != nil {
					t.Fatal(err)
				}
			} else if _, err := s.db.ExecContext(ctx, stmt); err != nil {
				t.Fatal(err)
			}
			if err := CheckADKUpgrade(ctx, path); !errors.Is(err, ErrADKUpgradeRequired) {
				t.Fatalf("restart preflight passed: %v", err)
			}
			if err := ActivateADKOnly(ctx, s.db); !errors.Is(err, ErrADKUpgradeRequired) {
				t.Fatalf("restart admitted invalid database: %v", err)
			}
		})
	}
}
