package runtime

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/sessiondb"
	"google.golang.org/adk/v2/session"
)

const (
	EngineEino = "eino"
	EngineADK  = "adk"
	adkAppName = "deerflow"
)

// EngineBinding names one immutable model history. A rewind or a verified
// migration publishes a new generation, without redirecting any old run.
type EngineBinding struct {
	Engine                           string
	Generation                       int64
	AppName, UserID, NativeSessionID string
}

// SetDefaultEngine opts the built-in host into native sessions after the
// ADK service has initialized. The legacy owner is a storage discriminator
// for imported history and custom engines, never an executable selection.
func (s *Store) SetDefaultEngine(engine string) error {
	if engine != EngineADK {
		return fmt.Errorf("%w: unsupported session engine %q", harness.ErrInvalidInput, engine)
	}
	s.adkDefault.Store(true)
	return nil
}

func (s *Store) HasADKSessions(ctx context.Context) (bool, error) {
	var found bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM harness_session_engines WHERE engine='adk')`).Scan(&found)
	return found, err
}

// This is a host migration. It must never advance eino_schema_migrations or
// create any of the official ADK tables in a database with ADK disabled.
func migrateSessionEngines(ctx context.Context, tx *sql.Tx) error {
	var version string
	err := tx.QueryRowContext(ctx, `SELECT value FROM harness_node_meta WHERE key='session_engines_version'`).Scan(&version)
	if err == nil && version == "2" {
		return nil
	}
	if err == nil && version != "1" {
		return fmt.Errorf("unsupported session engine schema %q", version)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	// Only the pre-migration snapshot is known to be Eino. Do not repeat
	// this backfill on startup or repair missing bindings from the default.
	if version == "" {
		_, err = tx.ExecContext(ctx, `
CREATE TABLE harness_session_engines (
 session_id TEXT NOT NULL REFERENCES harness_sessions(id) ON DELETE CASCADE,
 generation INTEGER NOT NULL CHECK(generation>0),
 engine TEXT NOT NULL CHECK(engine IN ('eino','adk')),
 app_name TEXT NOT NULL,user_id TEXT NOT NULL,native_session_id TEXT NOT NULL,
 active INTEGER NOT NULL DEFAULT 1 CHECK(active IN (0,1)),
 PRIMARY KEY(session_id,generation), UNIQUE(app_name,user_id,native_session_id));
CREATE UNIQUE INDEX harness_active_engine ON harness_session_engines(session_id) WHERE active=1;
CREATE TABLE harness_run_engines (
 run_id TEXT PRIMARY KEY REFERENCES harness_runs(id) ON DELETE CASCADE,
 session_id TEXT NOT NULL,generation INTEGER NOT NULL,
 FOREIGN KEY(session_id,generation) REFERENCES harness_session_engines(session_id,generation));
INSERT INTO harness_session_engines(session_id,generation,engine,app_name,user_id,native_session_id)
 SELECT id,1,'eino','','',id FROM harness_sessions;
INSERT INTO harness_run_engines(run_id,session_id,generation) SELECT id,session_id,1 FROM harness_runs;`)
		if err != nil {
			return err
		}
	}
	// The initial binding schema had no admission trigger. Preserve old
	// imports as non-reversible when no verification digest was captured.
	var oldImports bool
	if version == "1" {
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_table_info('harness_adk_imports')) AND NOT EXISTS(SELECT 1 FROM pragma_table_info('harness_adk_imports') WHERE name='snapshot_digest')`).Scan(&oldImports); err != nil {
			return err
		}
		if oldImports {
			if _, err = tx.ExecContext(ctx, `ALTER TABLE harness_adk_imports RENAME TO harness_adk_imports_v1`); err != nil {
				return err
			}
		}
	}
	_, err = tx.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS harness_adk_imports (
 session_id TEXT NOT NULL,generation INTEGER NOT NULL,source_head TEXT NOT NULL,
 native_count INTEGER NOT NULL,native_head TEXT NOT NULL,snapshot_digest TEXT NOT NULL,
 reverted INTEGER NOT NULL DEFAULT 0 CHECK(reverted IN (0,1)),PRIMARY KEY(session_id,generation),
 FOREIGN KEY(session_id,generation) REFERENCES harness_session_engines(session_id,generation) ON DELETE CASCADE);
CREATE TRIGGER IF NOT EXISTS harness_bind_run_engine AFTER INSERT ON harness_runs
BEGIN
 INSERT INTO harness_run_engines(run_id,session_id,generation)
 SELECT NEW.id,NEW.session_id,generation FROM harness_session_engines
 WHERE session_id=NEW.session_id AND active=1;
END;
INSERT INTO harness_node_meta(key,value) VALUES ('session_engines_version','2') ON CONFLICT(key) DO UPDATE SET value=excluded.value;`)
	if err == nil && oldImports {
		var hasEvents bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='events')`).Scan(&hasEvents); err != nil {
			return err
		}
		if hasEvents {
			_, err = tx.ExecContext(ctx, `INSERT INTO harness_adk_imports(session_id,generation,source_head,native_count,native_head,snapshot_digest)
				SELECT v.session_id, v.generation, v.source_head,
					COALESCE((SELECT COUNT(*) FROM events e JOIN harness_session_engines b
						ON b.session_id=v.session_id AND b.generation=v.generation AND b.engine='adk'
						WHERE e.app_name=b.app_name AND e.user_id=b.user_id AND e.session_id=b.native_session_id), 0),
					COALESCE((SELECT e.id FROM events e JOIN harness_session_engines b
						ON b.session_id=v.session_id AND b.generation=v.generation AND b.engine='adk'
						WHERE e.app_name=b.app_name AND e.user_id=b.user_id AND e.session_id=b.native_session_id
						ORDER BY e.timestamp DESC, e.id DESC LIMIT 1), ''),
					''
				FROM harness_adk_imports_v1 v`)
		} else {
			_, err = tx.ExecContext(ctx, `INSERT INTO harness_adk_imports(session_id,generation,source_head,native_count,native_head,snapshot_digest)
				SELECT session_id,generation,source_head,0,'','' FROM harness_adk_imports_v1`)
		}
		if err == nil {
			_, err = tx.ExecContext(ctx, `DROP TABLE harness_adk_imports_v1`)
		}
	}
	return err
}

func engineBinding(engine, nodeID, id string, generation int64) EngineBinding {
	b := EngineBinding{Engine: engine, Generation: generation, NativeSessionID: id}
	if engine == EngineADK {
		b.AppName, b.UserID = adkAppName, nodeID
		if generation > 1 {
			b.NativeSessionID += "-g" + strconv.FormatInt(generation, 10)
		}
	}
	return b
}

const bindingColumns = `b.session_id,b.engine,b.generation,b.app_name,b.user_id,b.native_session_id,(SELECT value FROM harness_node_meta WHERE key='node_id')`

func scanEngine(row scanner) (EngineBinding, error) {
	var b EngineBinding
	var id, node string
	if err := row.Scan(&id, &b.Engine, &b.Generation, &b.AppName, &b.UserID, &b.NativeSessionID, &node); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return EngineBinding{}, fmt.Errorf("%w: missing session engine binding", harness.ErrNotFound)
		}
		return EngineBinding{}, err
	}
	if id == "" || node == "" || b.Generation < 1 || (b.Engine != EngineADK && (b.Engine != EngineEino || b.Generation != 1)) || b != engineBinding(b.Engine, node, id, b.Generation) {
		return EngineBinding{}, fmt.Errorf("%w: invalid session engine binding", harness.ErrExecutionConflict)
	}
	return b, nil
}

func sessionEngine(ctx context.Context, q executionQuery, id string) (EngineBinding, error) {
	return scanEngine(q.QueryRowContext(ctx, `SELECT `+bindingColumns+` FROM harness_session_engines b WHERE b.session_id=? AND b.active=1`, id))
}

func runEngine(ctx context.Context, q executionQuery, id string) (EngineBinding, error) {
	return scanEngine(q.QueryRowContext(ctx, `SELECT `+bindingColumns+` FROM harness_run_engines r
    JOIN harness_runs h ON h.id=r.run_id AND h.session_id=r.session_id
    JOIN harness_session_engines b ON b.session_id=r.session_id AND b.generation=r.generation WHERE r.run_id=?`, id))
}

func (s *Store) SessionEngine(ctx context.Context, id string) (EngineBinding, error) {
	return sessionEngine(ctx, s.db, id)
}
func (s *Store) RunEngine(ctx context.Context, id string) (EngineBinding, error) {
	return runEngine(ctx, s.db, id)
}
func SessionEngineTx(ctx context.Context, tx *sql.Tx, id string) (EngineBinding, error) {
	return sessionEngine(ctx, tx, id)
}
func RunEngineTx(ctx context.Context, tx *sql.Tx, id string) (EngineBinding, error) {
	return runEngine(ctx, tx, id)
}

func (s *Store) createEngineTx(ctx context.Context, tx *sql.Tx, id, engine string, previous int64) (EngineBinding, error) {
	next := int64(1)
	if previous > 0 {
		// A verified import rollback can reactivate generation 1. Never
		// reuse a native session ID or accept a stale rollback token.
		if err := tx.QueryRowContext(ctx, `SELECT MAX(generation)+1 FROM harness_session_engines WHERE session_id=?`, id).Scan(&next); err != nil {
			return EngineBinding{}, err
		}
		r, err := tx.ExecContext(ctx, `UPDATE harness_session_engines SET active=0 WHERE session_id=? AND generation=? AND active=1`, id, previous)
		if err != nil {
			return EngineBinding{}, err
		}
		if n, err := r.RowsAffected(); err != nil || n != 1 {
			return EngineBinding{}, harness.ErrExecutionConflict
		}
	}
	b := engineBinding(engine, s.nodeID, id, next)
	if _, err := tx.ExecContext(ctx, `INSERT INTO harness_session_engines(session_id,generation,engine,app_name,user_id,native_session_id) VALUES(?,?,?,?,?,?)`, id, b.Generation, b.Engine, b.AppName, b.UserID, b.NativeSessionID); err != nil {
		return b, err
	}
	if b.Engine == EngineADK {
		svc, err := sessiondb.InTx(tx)
		if err != nil {
			return b, err
		}
		_, err = svc.Create(ctx, &session.CreateRequest{AppName: b.AppName, UserID: b.UserID, SessionID: b.NativeSessionID})
		if err != nil {
			return b, fmt.Errorf("create ADK session: %w", err)
		}
	}
	return b, nil
}

// SQLite freezes ownership at the INSERT, including for shared-budget runs.
// Validate it before accepting input. Never infer an unbound run on resume.
func validateRunAdmissionTx(ctx context.Context, tx *sql.Tx, sessionID, runID string) error {
	b, err := SessionEngineTx(ctx, tx, sessionID)
	if err != nil {
		return err
	}
	if b.Engine == EngineADK {
		var found bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sessions WHERE app_name=? AND user_id=? AND id=?)`, b.AppName, b.UserID, b.NativeSessionID).Scan(&found); err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%w: missing ADK session", harness.ErrExecutionConflict)
		}
	}
	run, err := RunEngineTx(ctx, tx, runID)
	if err != nil {
		return err
	}
	if run != b {
		return harness.ErrExecutionConflict
	}
	return nil
}

func checkRunEngineTx(ctx context.Context, tx *sql.Tx, sessionID, runID string) error {
	b, err := RunEngineTx(ctx, tx, runID)
	if err != nil {
		return fmt.Errorf("%w: run engine: %w", harness.ErrExecutionUnresumable, err)
	}
	owner, err := SessionEngineTx(ctx, tx, sessionID)
	if err != nil {
		return fmt.Errorf("%w: session engine: %w", harness.ErrExecutionUnresumable, err)
	}
	if owner != b {
		return fmt.Errorf("%w: session engine changed", harness.ErrExecutionUnresumable)
	}
	return nil
}

func deleteNativeSessionsTx(ctx context.Context, tx *sql.Tx, id string) error {
	rows, err := tx.QueryContext(ctx, `SELECT `+bindingColumns+` FROM harness_session_engines b WHERE b.session_id=?`, id)
	if err != nil {
		return err
	}
	var bindings []EngineBinding
	for rows.Next() {
		b, err := scanEngine(rows)
		if err != nil {
			rows.Close()
			return err
		}
		if b.Engine == EngineADK {
			bindings = append(bindings, b)
		}
	}
	rows.Close()
	if err = rows.Err(); err != nil || len(bindings) == 0 {
		return err
	}
	svc, err := sessiondb.InTx(tx)
	if err != nil {
		return err
	}
	for _, b := range bindings {
		if err = deletePrivateRoleSessionsTx(ctx, tx, svc, b, ""); err != nil {
			return err
		}
		if err = svc.Delete(ctx, &session.DeleteRequest{AppName: b.AppName, UserID: b.UserID, SessionID: b.NativeSessionID}); err != nil {
			return err
		}
	}
	return nil
}

// A child may notify an already completed parent. Its private conversation
// and its immediate callers must survive until that session is deleted.
// The stages are visible before role revisions are published in the same
// transaction. Ancestor lookup never changes the run or the budget root.
const retainedRoleSessions = `WITH RECURSIVE retained(run_id,role_id,root_id) AS (
 SELECT c.run_id,c.role_id,c.root_id FROM harness_role_contexts c
 JOIN harness_run_engines r ON r.run_id=c.run_id AND r.session_id=c.session_id
 UNION
 SELECT c.run_id,c.role_id,i.root_id FROM harness_role_context_stages c
 JOIN harness_agent_invocations i ON i.id=c.role_id
 UNION
 SELECT p.run_id,i.parent_id,p.root_id FROM retained p
 JOIN harness_agent_invocations i ON i.id=p.role_id AND i.root_id=p.root_id
 WHERE i.parent_id<>''
)`

// The role namespace is private to a single generation of one ADK history.
// Do not use LIKE here: '_' and '%' in a native ID are literal characters.
// During ordinary termination restrict deletion further to this run's roles.
func deletePrivateRoleSessionsTx(ctx context.Context, tx *sql.Tx, svc session.Service, b EngineBinding, runID string) error {
	prefix := "df-role:" + b.NativeSessionID + ":"
	query := `SELECT id FROM sessions
WHERE app_name=? AND user_id=? AND length(id)=length(?)+64 AND substr(id,1,length(?))=?
  AND substr(id,-64) NOT GLOB '*[^0-9a-f]*'`
	args := []any{b.AppName, b.UserID, prefix, prefix, prefix}
	if runID != "" {
		query = retainedRoleSessions + " " + query + ` AND 'role/'||substr(id,-64) IN (
 SELECT d.invocation_id FROM harness_foreground_delegations d WHERE d.run_id=?
 AND NOT EXISTS(SELECT 1 FROM retained p JOIN harness_agent_invocations i ON i.root_id=p.root_id AND i.id=p.role_id
                WHERE p.run_id=d.run_id AND p.role_id=d.invocation_id))`
		args = append(args, runID)
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		if err = svc.Delete(ctx, &session.DeleteRequest{AppName: b.AppName, UserID: b.UserID, SessionID: id}); err != nil {
			return err
		}
	}
	return nil
}

func discardExecutionCheckpointTx(ctx context.Context, tx *sql.Tx, runID string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM eino_checkpoints WHERE id=?`, "harness/turn/v1/"+runID); err != nil {
		return err
	}
	return discardRoleSessionsTx(ctx, tx, runID)
}

func discardRoleSessionsTx(ctx context.Context, tx *sql.Tx, runID string) error {
	var enabled bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='harness_foreground_delegations')
AND EXISTS(SELECT 1 FROM harness_run_engines r JOIN harness_session_engines b ON b.session_id=r.session_id AND b.generation=r.generation
           WHERE r.run_id=? AND b.engine='adk')`, runID).Scan(&enabled)
	if err != nil || !enabled {
		return err
	}
	var delegated bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM harness_foreground_delegations WHERE run_id=?)`, runID).Scan(&delegated); err != nil || !delegated {
		return err
	}
	b, err := RunEngineTx(ctx, tx, runID)
	if err != nil {
		return err
	}
	svc, err := sessiondb.InTx(tx)
	if err != nil {
		return err
	}
	return deletePrivateRoleSessionsTx(ctx, tx, svc, b, runID)
}
