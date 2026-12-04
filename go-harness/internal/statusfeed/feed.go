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

type versions struct{ tree, execution, budget int64 }

type Change struct {
	SessionID string `json:"sessionId"`
	Revision  int64  `json:"revision"`
	Tree      bool   `json:"tree"`
	Execution bool   `json:"execution"`
	Budget    bool   `json:"budget"`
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
	feed     *Feed
	session  string
	wake     chan struct{}
	external atomic.Bool
}

var activeFeeds sync.Map
var nextID atomic.Int64

func init() {
	// Only connection-local triggers call this function. Older binaries and
	// other SQLite clients can open the same database without registering it.
	sqlite.MustRegisterScalarFunction("deerflow_status_wake", 2, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		if feed, ok := activeFeeds.Load(args[0]); ok {
			if session, ok := args[1].(string); ok {
				feed.(*Feed).signal(session, false)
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
	if _, err = tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS harness_status_versions (
 session_id TEXT PRIMARY KEY REFERENCES harness_sessions(id) ON DELETE CASCADE,
 tree INTEGER NOT NULL DEFAULT 0, execution INTEGER NOT NULL DEFAULT 0, budget INTEGER NOT NULL DEFAULT 0)`); err != nil {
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

func (f *Feed) ExternalChanged(session string) {
	if f != nil {
		f.signal(session, true)
	}
}

func (f *Feed) signal(session string, external bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for w := range f.watches[session] {
		if external {
			w.external.Store(true)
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
		external := w.external.Swap(false)
		var v versions
		// A trigger may wake us before COMMIT. Reading on the host's single
		// connection waits for completion and filters out rolled-back changes.
		err := w.feed.db.QueryRowContext(ctx, "SELECT tree,execution,budget FROM harness_status_versions WHERE session_id=?", w.session).Scan(&v.tree, &v.execution, &v.budget)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if revision > 0 && last == v && !external {
			continue
		}
		revision++
		change := Change{
			SessionID: w.session, Revision: revision, Tree: external || last.tree != v.tree,
			Execution: last.execution != v.execution, Budget: last.budget != v.budget,
		}
		if err := send(change); err != nil {
			return err
		}
		last = v
	}
}
