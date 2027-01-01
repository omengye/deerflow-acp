// deerflow-engine-migrate converts explicitly selected histories in an offline
// SQLite snapshot. It never opens a host, starts a worker or modifies its input.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/sessiondb"
	hr "github.com/omengye/deerflow-acp/go-harness/internal/runtime"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
	driver "modernc.org/sqlite"
)

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdout, os.Stderr); err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "deerflow-engine-migrate:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out, diagnostics io.Writer) error {
	flags := flag.NewFlagSet("deerflow-engine-migrate", flag.ContinueOnError)
	flags.SetOutput(diagnostics)
	src := flags.String("db", "", "existing trusted SQLite snapshot (read-only)")
	dir := flags.String("out", "", "new directory for the converted database, named harness.db")
	undo := flags.Bool("rollback", false, "reverse an unchanged import in the new copy")
	var ids []string
	seen := map[string]bool{}
	flags.Func("session", "foreground session ID to convert (repeatable)", func(id string) error {
		if id == "" || strings.TrimSpace(id) != id || seen[id] {
			return errors.New("expected a unique session ID")
		}
		ids = append(ids, id)
		seen[id] = true
		return nil
	})
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || strings.TrimSpace(*src) == "" || strings.TrimSpace(*dir) == "" || len(ids) == 0 {
		return errors.New("provide -db, -out and at least one -session")
	}
	dest, err := filepath.Abs(*dir)
	if err != nil {
		return err
	}
	// Requiring a new directory also excludes stale WAL, SHM and journal files.
	if err = os.Mkdir(dest, 0700); err != nil {
		return err
	}
	work := filepath.Join(dest, "snapshot.partial")
	published := false
	defer func() {
		for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
			_ = os.Remove(work + suffix)
		}
		if !published {
			_ = os.Remove(dest)
		}
	}()
	if err = backup(ctx, *src, work); err != nil {
		return err
	}
	report, err := convert(ctx, work, ids, *undo)
	if err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = os.Rename(work, filepath.Join(dest, "harness.db")); err != nil {
		return err
	}
	published = true
	return json.NewEncoder(out).Encode(report)
}

// A plain file copy could drop committed WAL pages. The SQLite backup API
// reads one consistent snapshot and writes only to our private working file.
func backup(ctx context.Context, src, work string) error {
	db, err := sqlite.OpenReadOnly(src)
	if err != nil {
		return err
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	path := filepath.ToSlash(work)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	uri := (&url.URL{Scheme: "file", Path: path}).String()
	return conn.Raw(func(c any) error {
		d, ok := c.(interface {
			NewBackup(string) (*driver.Backup, error)
		})
		if !ok {
			return errors.New("missing SQLite backup support")
		}
		b, err := d.NewBackup(uri)
		if err != nil {
			return err
		}
		for more := true; more && err == nil; {
			if err = ctx.Err(); err != nil {
				break
			}
			more, err = b.Step(256)
		}
		return errors.Join(err, b.Finish())
	})
}

func convert(ctx context.Context, work string, ids []string, undo bool) (report hr.EngineMigrationReport, err error) {
	// Refuse unknown versions and split ownership before running migrations.
	db, err := sqlite.OpenReadOnly(work)
	if err != nil {
		return report, err
	}
	initial, err := hr.InspectEngineMigration(ctx, db)
	if err = errors.Join(err, db.Close()); err != nil {
		return report, err
	}
	if initial.InvalidBindings != 0 {
		return report, errors.New("invalid source engine bindings")
	}
	native, err := sqlite.Open(work)
	if err != nil {
		return report, err
	}
	defer func() { err = errors.Join(err, native.Close()) }()
	store, err := hr.NewStore(ctx, native.DB())
	if err != nil {
		return report, err
	}
	if _, err = sessiondb.New(native.DB()); err != nil {
		return report, err
	}
	service := hr.NewService(store, nil, "")
	const owner = "offline"
	for index, id := range ids {
		if _, err = service.Coordinator.Attach(id, owner); err != nil {
			return report, err
		}
		state, e := service.ConversationTurns(ctx, owner, id)
		if e == nil {
			if undo {
				e = service.RollbackConversationImport(ctx, owner, id, state.HeadEventID)
			} else {
				_, e = service.MigrateConversationToADK(ctx, owner, id, state.HeadEventID)
			}
		}
		if e != nil {
			return report, fmt.Errorf("session #%d: %w", index+1, e)
		}
	}
	report, err = store.InspectEngineMigration(ctx)
	if err != nil {
		return report, err
	}
	if report.InvalidBindings != 0 || report.ADKSessions+report.EinoSessions != initial.ADKSessions+initial.EinoSessions {
		return report, errors.New("invalid destination engine bindings")
	}
	var check string
	if err = native.DB().QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&check); err != nil {
		return report, err
	}
	if check != "ok" {
		return report, errors.New("destination failed SQLite integrity check")
	}
	var invalid bool
	if err = native.DB().QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_foreign_key_check)").Scan(&invalid); err != nil {
		return report, err
	}
	if invalid {
		return report, errors.New("destination failed foreign key check")
	}
	var busy, logged, flushed int
	if err = native.DB().QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &logged, &flushed); err != nil {
		return report, err
	}
	if busy != 0 || logged != flushed {
		return report, errors.New("incomplete destination checkpoint")
	}
	return report, nil
}
