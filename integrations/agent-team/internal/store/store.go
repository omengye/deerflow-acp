// Package store keeps team records in SQLite. The service, the CLI and every
// member's MCP tool process share one database, so each rule that compares
// and writes runs inside one immediate transaction.
package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

var ErrNotFound = errors.New("not found")

type Store struct {
	db  *sql.DB
	now func() time.Time
}

const schema = `
CREATE TABLE IF NOT EXISTS teams (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	goal TEXT NOT NULL,
	creation_fingerprint TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS members (
	team_id TEXT NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
	id TEXT NOT NULL,
	seq INTEGER NOT NULL,
	name TEXT NOT NULL,
	profile TEXT NOT NULL,
	description TEXT NOT NULL DEFAULT '',
	removed_at TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (team_id, id),
	UNIQUE (team_id, name)
);
CREATE TABLE IF NOT EXISTS jobs (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	id TEXT NOT NULL UNIQUE,
	team_id TEXT NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
	member_id TEXT NOT NULL,
	source_member_id TEXT NOT NULL DEFAULT '',
	kind TEXT NOT NULL,
	root TEXT NOT NULL,
	parent_id TEXT NOT NULL DEFAULT '',
	text TEXT NOT NULL,
	status TEXT NOT NULL,
	input TEXT NOT NULL DEFAULT '',
	session_id TEXT NOT NULL DEFAULT '',
	message_id TEXT NOT NULL DEFAULT '',
	run_id TEXT NOT NULL DEFAULT '',
	result TEXT,
	result_truncated INTEGER NOT NULL DEFAULT 0,
	error TEXT NOT NULL DEFAULT '',
	permission TEXT NOT NULL DEFAULT '',
	decision TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	completed_at TEXT,
	tools_used INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS jobs_unfinished ON jobs(status) WHERE status NOT IN ('completed','failed','cancelled');
CREATE INDEX IF NOT EXISTS jobs_team ON jobs(team_id, seq);
CREATE INDEX IF NOT EXISTS jobs_root ON jobs(team_id, root);
CREATE TABLE IF NOT EXISTS task_policies (
	root TEXT PRIMARY KEY REFERENCES jobs(id) ON DELETE CASCADE,
	access TEXT NOT NULL DEFAULT '', target TEXT NOT NULL DEFAULT '',
	write_key TEXT NOT NULL DEFAULT '', revision INTEGER NOT NULL DEFAULT 1,
	cancel_requested INTEGER NOT NULL DEFAULT 0, evidence TEXT NOT NULL DEFAULT '',
	submission TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX IF NOT EXISTS task_writer ON task_policies(write_key) WHERE write_key<>'';
CREATE TABLE IF NOT EXISTS task_artifact_leases (
	artifact TEXT PRIMARY KEY, root TEXT NOT NULL REFERENCES jobs(id) ON DELETE CASCADE
);
-- Full answers longer than the excerpt kept in jobs.result.
CREATE TABLE IF NOT EXISTS job_outputs (
	job_id TEXT PRIMARY KEY,
	team_id TEXT NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
	text TEXT NOT NULL
);
-- Bounded per-job tool invocation records for process inspection.
CREATE TABLE IF NOT EXISTS job_tool_calls (
	job_id TEXT NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
	seq INTEGER NOT NULL,
	call_id TEXT NOT NULL,
	name TEXT NOT NULL,
	status TEXT NOT NULL,
	receipt_state TEXT NOT NULL DEFAULT '',
	summary TEXT NOT NULL DEFAULT '',
	error TEXT NOT NULL DEFAULT '',
	started_at TEXT NOT NULL DEFAULT '',
	completed_at TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (job_id, call_id)
);
CREATE INDEX IF NOT EXISTS job_tool_calls_order ON job_tool_calls(job_id, seq);
-- The change feed read by watch and wait, written with each change.
CREATE TABLE IF NOT EXISTS events (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	team_id TEXT NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
	root TEXT NOT NULL DEFAULT '',
	job_id TEXT NOT NULL DEFAULT '',
	kind TEXT NOT NULL,
	status TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS events_team ON events(team_id, seq);
CREATE INDEX IF NOT EXISTS events_root ON events(root, seq);
-- Requests whose finished chain left through retention. A retried request
-- key finds its tombstone instead of running again.
CREATE TABLE IF NOT EXISTS tombstones (
	id TEXT PRIMARY KEY,
	team_id TEXT NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
	member_id TEXT NOT NULL,
	root TEXT NOT NULL,
	fingerprint TEXT NOT NULL,
	status TEXT NOT NULL,
	task_status TEXT NOT NULL DEFAULT '',
	purged_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS task_runs (
    seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE,
    thread TEXT NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
    team_id TEXT NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
    fingerprint TEXT NOT NULL, status TEXT NOT NULL, data TEXT NOT NULL,
    member_id TEXT NOT NULL, updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS task_runs_thread ON task_runs(thread,seq);
CREATE INDEX IF NOT EXISTS task_runs_pending ON task_runs(status)
    WHERE status NOT IN ('completed','failed','cancelled');
CREATE TABLE IF NOT EXISTS run_roots (
    root TEXT PRIMARY KEY REFERENCES jobs(id) ON DELETE CASCADE,
    run_id TEXT NOT NULL REFERENCES task_runs(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS run_roots_run ON run_roots(run_id);
CREATE TABLE IF NOT EXISTS thread_titles (
    root TEXT PRIMARY KEY REFERENCES jobs(id) ON DELETE CASCADE, title TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS meta (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL
);`

// Open creates or opens the database. WAL lets the service, CLI and tool
// processes read while one of them writes.
func Open(path string) (*Store, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("database path must be absolute: %s", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(10000)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "synchronous(FULL)")
	q.Set("_txlock", "immediate")
	p := filepath.ToSlash(path)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p // Windows drive path in a file URI
	}
	u := url.URL{Scheme: "file", Path: p, RawQuery: q.Encode()}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err = db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("prepare database: %w", err)
	}
	if err = migrate(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("upgrade database: %w", err)
	}
	return &Store{db: db, now: func() time.Time { return time.Now().UTC() }}, nil
}

// migrate adds columns introduced after the first release.
func migrate(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, c := range []struct{ table, column, def string }{
		{"teams", "creation_fingerprint", "TEXT NOT NULL DEFAULT ''"},
		{"members", "removed_at", "TEXT NOT NULL DEFAULT ''"},
		{"jobs", "tools_used", "INTEGER NOT NULL DEFAULT 0"},
		{"jobs", "scope_id", "TEXT NOT NULL DEFAULT ''"},
		{"jobs", "profile", "TEXT NOT NULL DEFAULT ''"},
		{"jobs", "tool_mode", "TEXT NOT NULL DEFAULT ''"},
		{"jobs", "tool_key", "TEXT NOT NULL DEFAULT ''"},
		{"jobs", "approval_version", "INTEGER NOT NULL DEFAULT 0"},
		{"jobs", "timeout_minutes", "INTEGER NOT NULL DEFAULT 0"},
		{"jobs", "timed_out", "INTEGER NOT NULL DEFAULT 0"},
		{"run_roots", "open_failures", "INTEGER NOT NULL DEFAULT 0"},
		{"tombstones", "task_status", "TEXT NOT NULL DEFAULT ''"},
		{"task_policies", "submission", "TEXT NOT NULL DEFAULT ''"},
		{"task_policies", "artifact_sha256", "TEXT NOT NULL DEFAULT ''"},
		{"task_policies", "brief", "TEXT NOT NULL DEFAULT ''"},
	} {
		var n int
		if err := tx.QueryRow(`SELECT count(*) FROM pragma_table_info(?) WHERE name=?`, c.table, c.column).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			if _, err := tx.Exec(`ALTER TABLE ` + c.table + ` ADD COLUMN ` + c.column + ` ` + c.def); err != nil {
				return err
			}
		}
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO task_artifact_leases(artifact,root) SELECT write_key,root FROM task_policies WHERE write_key<>''`); err != nil {
		return err
	}
	if err := dropLegacyMode(tx); err != nil {
		return err
	}
	// Each task conversation is a queue (see Executing).
	if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS jobs_scope ON jobs(team_id, member_id, scope_id, seq) WHERE status NOT IN ('completed','failed','cancelled')`); err != nil {
		return err
	}
	if err := migrateHandoffClocks(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// dropLegacyMode retires the persistent-conversation mode: every job now runs
// in an isolated task conversation. Unfinished jobs of that mode cannot be
// continued, so they fail with a note; their history stays readable. The
// shared message record and public state only fed that mode.
func dropLegacyMode(tx *sql.Tx) error {
	now := stamp(time.Now())
	if _, err := tx.Exec(`INSERT INTO events(team_id,root,job_id,kind,status,created_at)
		SELECT team_id,root,id,'job','failed',? FROM jobs WHERE scope_id='' AND status NOT IN ('completed','failed','cancelled') ORDER BY seq`, now); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE jobs SET status='failed',permission='',decision='',completed_at=?,error=? WHERE scope_id='' AND status NOT IN ('completed','failed','cancelled')`,
		now, legacyJobNote); err != nil {
		return err
	}
	for _, table := range []string{"messages", "state_entries"} {
		if _, err := tx.Exec(`DROP TABLE IF EXISTS ` + table); err != nil {
			return err
		}
	}
	return nil
}

const legacyJobNote = "This request used the removed persistent member conversation mode and was not continued; submit it again as a task"

func (s *Store) Close() error { return s.db.Close() }

// MCPSecret returns a persistent 32-byte HMAC secret stored in the team
// database so scoped HTTP MCP tokens remain deterministic across restarts.
func (s *Store) MCPSecret(ctx context.Context) ([]byte, error) {
	var raw string
	err := s.tx(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key='mcp_secret'`).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			buf := make([]byte, 32)
			if _, err = rand.Read(buf); err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO meta(key,value) VALUES('mcp_secret',?)`, hex.EncodeToString(buf)); err != nil {
				return err
			}
			err = tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key='mcp_secret'`).Scan(&raw)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	secret, err := hex.DecodeString(raw)
	if err != nil || len(secret) != 32 {
		return nil, fmt.Errorf("invalid stored mcp_secret")
	}
	return secret, nil
}

// SetClock replaces the time source in tests.
func (s *Store) SetClock(now func() time.Time) { s.now = now }

func (s *Store) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func parseTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, s)
	return t
}

type querier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}
