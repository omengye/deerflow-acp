// deerflow-engine-inspect reports migration readiness without starting a host,
// running migrations, opening a provider, or claiming work.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/internal/runtime"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
)

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdout, os.Stderr); err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "deerflow-engine-inspect:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out, diagnostics io.Writer) error {
	flags := flag.NewFlagSet("deerflow-engine-inspect", flag.ContinueOnError)
	flags.SetOutput(diagnostics)
	path := flags.String("db", "", "path to an existing DeerFlow SQLite file (required, read-only)")
	require := flags.String("require", "", "optionally fail if the inventory does not permit adk-only or eino-only")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || strings.TrimSpace(*path) == "" {
		return errors.New("supply an explicit database path with -db")
	}
	if *require != "" && *require != "adk-only" && *require != "eino-only" {
		return errors.New("-require must be adk-only or eino-only")
	}
	db, err := sqlite.OpenReadOnly(*path)
	if err != nil {
		return err
	}
	defer db.Close()
	report, err := runtime.InspectEngineMigration(ctx, db)
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	if err = encoder.Encode(report); err != nil {
		return err
	}
	if *require == "adk-only" && !report.CanRetireEino || *require == "eino-only" && !report.CanUseEinoOnly {
		return fmt.Errorf("database does not meet the %s migration gate", *require)
	}
	return nil
}
