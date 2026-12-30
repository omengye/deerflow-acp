// Package statusfeed wakes attached clients when a runtime-status projection changes.
package statusfeed

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"modernc.org/sqlite"
)

type versions struct{ tree, execution, budget, overview int64 }

type Change struct {
	SessionID string `json:"sessionId"`
	Revision  int64  `json:"revision"`
	Tree      bool   `json:"tree"`
	Execution bool   `json:"execution"`
	Budget    bool   `json:"budget"`
	Overview  bool   `json:"overview"`
}

type Feed struct {
	driver.Connector
	db      *sql.DB
	id      int64
	setup   atomic.Pointer[string]
	mu      sync.Mutex
	watches map[string]map[*Watch]struct{}
}

type Watch struct {
	feed    *Feed
	session string
	wake    chan struct{}
	pending atomic.Uint32
}

// Non-durable changes can share a wake-up with one another and a SQL commit.
const (
	treeChanged uint32 = 1 << iota
	executionChanged
	overviewChanged
)

var activeFeeds sync.Map
var nextID atomic.Int64

func init() {
	// Only connection-local triggers call this function. Older binaries and
	// other SQLite clients can open the same database without registering it.
	sqlite.MustRegisterScalarFunction("deerflow_status_wake", 2, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		if feed, ok := activeFeeds.Load(args[0]); ok {
			if session, ok := args[1].(string); ok {
				feed.(*Feed).signal(session, 0)
			}
		}
		return nil, nil
	})
}

func Open(dsn string) (*sql.DB, *Feed, error) {
	connector, err := sqlite.NewConnector(dsn)
	if err != nil {
		return nil, nil, err
	}
	f := &Feed{Connector: connector, id: nextID.Add(1), watches: make(map[string]map[*Watch]struct{})}
	f.db = sql.OpenDB(f)
	return f.db, f, nil
}

func (f *Feed) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := f.Connector.Connect(ctx)
	if err == nil {
		if setup := f.setup.Load(); setup != nil {
			if _, err = conn.(driver.ExecerContext).ExecContext(ctx, *setup, nil); err != nil {
				_ = conn.Close()
				return nil, err
			}
		}
	}
	return conn, err
}

// Enable runs after the native host has migrated all the source tables, before
// starting workers. Its exclusive data-directory lock and single-connection
// writer ensure every mutation uses these triggers, including after reconnect.
func (f *Feed) Enable(ctx context.Context) error {
	conn, err := f.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = ensureVersions(ctx, tx); err != nil {
		return err
	}
	setup := triggers(f.id)
	if _, err = tx.ExecContext(ctx, setup); err != nil {
		return fmt.Errorf("install runtime status notifications: %w", err)
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	activeFeeds.Store(f.id, f)
	f.setup.Store(&setup)
	return nil
}

func ensureVersions(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS harness_status_versions (
 session_id TEXT PRIMARY KEY REFERENCES harness_sessions(id) ON DELETE CASCADE,
 tree INTEGER NOT NULL DEFAULT 0, execution INTEGER NOT NULL DEFAULT 0, budget INTEGER NOT NULL DEFAULT 0,
 overview INTEGER NOT NULL DEFAULT 0)`); err != nil {
		return err
	}
	var present bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_table_info('harness_status_versions') WHERE name='overview')`).Scan(&present); err != nil {
		return err
	}
	if !present {
		_, err := tx.ExecContext(ctx, "ALTER TABLE harness_status_versions ADD COLUMN overview INTEGER NOT NULL DEFAULT 0")
		return err
	}
	return nil
}

// Schedule tables are migrated after the runtime tables. Install these
// triggers before the scheduler starts and retain them on writer reconnect.
func (f *Feed) EnableSchedules(ctx context.Context) error {
	base := f.setup.Load()
	if base == nil {
		return errors.New("runtime status notifications not enabled")
	}
	conn, err := f.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	extra := scheduleTriggers()
	if _, err = conn.ExecContext(ctx, extra); err != nil {
		return fmt.Errorf("install schedule status notifications: %w", err)
	}
	setup := *base + extra
	f.setup.Store(&setup)
	return nil
}

func (f *Feed) Close() { activeFeeds.Delete(f.id) }

func (f *Feed) Subscribe(session string) *Watch {
	w := &Watch{feed: f, session: session, wake: make(chan struct{}, 1)}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.watches[session] == nil {
		f.watches[session] = make(map[*Watch]struct{})
	}
	f.watches[session][w] = struct{}{}
	w.wake <- struct{}{}
	return w
}

func (w *Watch) Close() {
	f := w.feed
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.watches[w.session], w)
	if len(f.watches[w.session]) == 0 {
		delete(f.watches, w.session)
	}
}

// Wait blocks until the watched session receives a status signal, fallback
// elapses, or ctx is cancelled.
func (w *Watch) Wait(ctx context.Context, fallback time.Duration) error {
	if fallback <= 0 {
		fallback = 5 * time.Second
	}
	timer := time.NewTimer(fallback)
	defer func() {
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-w.wake:
		return nil
	case <-timer.C:
		return nil
	}
}

func (f *Feed) ExternalChanged(session string) {
	f.signal(session, treeChanged|overviewChanged)
	if f == nil || f.setup.Load() == nil {
		return
	}
	// External approval queues and channel actions do not always change a
	// database row. They call us outside transactions. Route a past topic's
	// notice to its active Bot without attaching that topic or exposing its ID.
	f.mu.Lock()
	other := len(f.watches) > 1 || len(f.watches) == 1 && len(f.watches[session]) == 0
	f.mu.Unlock()
	if !other {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var main string
	query := "SELECT id FROM (" + fmt.Sprintf(overviewOwners, "?1") + ") WHERE id<>?1"
	if f.db.QueryRowContext(ctx, query, session).Scan(&main) == nil {
		f.signal(main, overviewChanged)
	}
}

func (f *Feed) ActivityChanged(session string) {
	f.signal(session, treeChanged)
}

func (f *Feed) ExecutionChanged(session string) {
	f.signal(session, executionChanged)
}

func (f *Feed) signal(session string, scopes uint32) {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for w := range f.watches[session] {
		if scopes != 0 {
			w.pending.Or(scopes)
		}
		select {
		case w.wake <- struct{}{}:
		default:
		}
	}
}

func (w *Watch) Serve(ctx context.Context, send func(Change) error) error {
	var last versions
	var revision int64
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-w.wake:
		}
		// A burst of ledger settlements needs one read. No timer runs while idle.
		timer := time.NewTimer(120 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		select {
		case <-w.wake:
		default:
		}
		pending := w.pending.Swap(0)
		var v versions
		// A trigger may wake us before COMMIT. Reading on the host's single
		// connection waits for completion and filters out rolled-back changes.
		err := w.feed.db.QueryRowContext(ctx, "SELECT tree,execution,budget,overview FROM harness_status_versions WHERE session_id=?", w.session).Scan(&v.tree, &v.execution, &v.budget, &v.overview)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if revision > 0 && last == v && pending == 0 {
			continue
		}
		revision++
		change := Change{
			SessionID: w.session, Revision: revision,
			Tree:      pending&treeChanged != 0 || last.tree != v.tree,
			Execution: pending&executionChanged != 0 || last.execution != v.execution,
			Budget:    last.budget != v.budget,
			Overview:  pending&overviewChanged != 0 || last.overview != v.overview,
		}
		if err := send(change); err != nil {
			return err
		}
		last = v
	}
}
