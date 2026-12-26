package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/MohamedElGourany/drydock/internal/pgwire"
	"github.com/MohamedElGourany/drydock/internal/stats"
)

const snapshotUsage = `usage: DATABASE_URL=postgres://... drydock snapshot [flags]

Saves how many rows and bytes the tables of a database have, and for each column
the share of NULLs, the number of different values and the usual width. This is
the only command that connects to a real database. It reads the catalog and the
statistics in one read-only transaction with short timeouts, and never a table.

`

func runSnapshot(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("snapshot", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() {
		fmt.Fprint(stderr, snapshotUsage)
		flags.PrintDefaults()
	}
	env := flags.String("env", "DATABASE_URL", "environment variable with the address. It is not a flag, so that the password does not show up in the list of processes")
	path := flags.String("o", "drydock.stats.json", "file to write")
	queries := flags.Int("queries", 0, "also save this many of the most frequent queries from pg_stat_statements, without their constants")
	if err := flags.Parse(args); err != nil {
		return err
	}
	dsn := os.Getenv(*env)
	if dsn == "" {
		return errors.New("set " + *env + " to the address of the database")
	}
	cfg, err := pgwire.ParseConfig(dsn)
	if err != nil {
		return err
	}
	s, err := stats.Take(ctx, cfg, *queries)
	if err != nil {
		return err
	}
	if err := s.Save(*path); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Saved the sizes of %d tables of %s to %s.\n", len(s.Tables), cfg, *path)
	return nil
}
