// deerflow-engine-migrate converts explicitly selected histories in an offline
// SQLite snapshot. It never opens a host, starts a worker or modifies its input.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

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
	converter := flags.String("converter", "", "absolute local path to the trusted offline converter (defaults to the executable directory)")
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
	exe, err := converterPath(*converter)
	if err != nil {
		return err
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
	stage := filepath.Join(dest, "converted.partial")
	published := false
	defer func() {
		_ = os.RemoveAll(stage)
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
	report, err := convert(ctx, exe, work, stage, ids, *undo, diagnostics)
	if err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = os.Rename(filepath.Join(stage, "harness.db"), filepath.Join(dest, "harness.db")); err != nil {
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

func converterPath(configured string) (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	self, err = filepath.EvalSymlinks(self)
	if err != nil {
		return "", err
	}
	if configured == "" {
		name := "deerflow-engine-converter"
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		configured = filepath.Join(filepath.Dir(self), name)
	}
	if !filepath.IsAbs(configured) || strings.HasPrefix(filepath.ToSlash(configured), "//") {
		return "", errors.New("-converter requires an absolute local path")
	}
	// Never resolve the converter via PATH, a database directory or an alias
	// back to this frontend. A converter runs with the operator's authority.
	info, err := os.Lstat(configured)
	if err != nil {
		return "", fmt.Errorf("locate trusted offline converter (use -converter): %w", err)
	}
	own, err := os.Stat(self)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || os.SameFile(info, own) {
		return "", errors.New("invalid offline converter")
	}
	return configured, nil
}

func inspect(ctx context.Context, path string) (report hr.EngineMigrationReport, err error) {
	db, err := sqlite.OpenReadOnly(path)
	if err != nil {
		return report, err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	return hr.InspectEngineMigration(ctx, db)
}

// The transition binary is the only component that decodes legacy messages.
// It receives a consistent private SQLite copy, never the operator's source.
func convert(ctx context.Context, exe, work, stage string, ids []string, undo bool, diagnostics io.Writer) (hr.EngineMigrationReport, error) {
	initial, err := inspect(ctx, work)
	if err != nil {
		return initial, err
	}
	if initial.InvalidBindings != 0 {
		return initial, errors.New("invalid source engine bindings")
	}
	args := []string{"-db", work, "-out", stage}
	for _, id := range ids {
		args = append(args, "-session", id)
	}
	if undo {
		args = append(args, "-rollback")
	}
	var stdout bytes.Buffer
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Stdout = &stdout
	cmd.Stderr = diagnostics
	if err = cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return initial, ctx.Err()
		}
		return initial, fmt.Errorf("offline converter failed: %w", err)
	}
	var claimed hr.EngineMigrationReport
	if json.Unmarshal(stdout.Bytes(), &claimed) != nil {
		return initial, errors.New("invalid converter report")
	}
	want := "adk"
	if undo {
		want = "eino"
	}
	changed, err := countEngineDelta(ctx, work, ids, want)
	if err != nil {
		return initial, err
	}
	delta := changed
	if undo {
		delta = -changed
	}
	return verifyWithDelta(ctx, stage, initial, claimed, ids, undo, delta)
}

func countEngineDelta(ctx context.Context, src string, ids []string, want string) (int, error) {
	db, err := sqlite.OpenReadOnly(src)
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	var hasTable bool
	if err = db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='harness_session_engines')").Scan(&hasTable); err != nil {
		return 0, err
	}
	if !hasTable {
		if want == "adk" {
			return len(ids), nil
		}
		return 0, nil
	}
	changed := 0
	for _, id := range ids {
		var owner string
		err := db.QueryRowContext(ctx, "SELECT engine FROM harness_session_engines WHERE session_id=? AND active=1", id).Scan(&owner)
		if err != nil {
			owner = "eino"
		}
		if owner != want {
			changed++
		}
	}
	return changed, nil
}

func verify(ctx context.Context, stage string, initial, claimed hr.EngineMigrationReport, ids []string, undo bool) (report hr.EngineMigrationReport, err error) {
	delta := len(ids)
	if undo {
		delta = -delta
	}
	return verifyWithDelta(ctx, stage, initial, claimed, ids, undo, delta)
}

func verifyWithDelta(ctx context.Context, stage string, initial, claimed hr.EngineMigrationReport, ids []string, undo bool, delta int) (report hr.EngineMigrationReport, err error) {
	path := filepath.Join(stage, "harness.db")
	info, err := os.Lstat(stage)
	if err != nil || !info.IsDir() {
		return report, errors.New("missing converter output directory")
	}
	info, err = os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return report, errors.New("missing converted database")
	}
	// Only the main database is published. Never strand committed WAL pages.
	for _, suffix := range []string{"-wal", "-journal"} {
		st, e := os.Lstat(path + suffix)
		if errors.Is(e, os.ErrNotExist) {
			continue
		}
		if e != nil || !st.Mode().IsRegular() || st.Size() != 0 {
			return report, errors.New("incomplete destination checkpoint")
		}
	}
	db, err := sqlite.OpenReadOnly(path)
	if err != nil {
		return report, err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	report, err = hr.InspectEngineMigration(ctx, db)
	if err != nil {
		return report, err
	}
	want := "adk"
	if undo {
		want = "eino"
	}
	if report != claimed || report.InvalidBindings != 0 || report.ADKSessions != initial.ADKSessions+delta || report.EinoSessions != initial.EinoSessions-delta {
		return report, errors.New("invalid destination engine bindings")
	}
	for i, id := range ids {
		var owner string
		if err = db.QueryRowContext(ctx, "SELECT engine FROM harness_session_engines WHERE session_id=? AND active=1", id).Scan(&owner); err != nil || owner != want {
			return report, fmt.Errorf("session #%d: invalid destination engine", i+1)
		}
	}
	var check string
	if err = db.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&check); err != nil {
		return report, err
	}
	if check != "ok" {
		return report, errors.New("destination failed SQLite integrity check")
	}
	var invalid bool
	if err = db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_foreign_key_check)").Scan(&invalid); err != nil {
		return report, err
	}
	if invalid {
		return report, errors.New("destination failed foreign key check")
	}
	return report, nil
}
